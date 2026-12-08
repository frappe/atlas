#!/usr/bin/env python3
"""Check the Metal PlusCal models with TLC, and draw their state charts.

    python3 formal/tlc.py check                     every model and config
    python3 formal/tlc.py check --quick             skip the slow <Model>Full.cfg configs, as CI does
    python3 formal/tlc.py check WakeAdmission       the configs of one model
    python3 formal/tlc.py chart MigrationLiveness --view destination
    python3 formal/tlc.py docs [--check]            rebuild the Mermaid charts in the handbook page

Each <Model>.tla has one or more <Model>*.cfg files. Output goes to formal/.tmp.
Set TLA2TOOLS to use a local tla2tools.jar. Otherwise the pinned release is downloaded once.
"""

import argparse
import collections
import hashlib
import os
import re
import shutil
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

FORMAL = Path(__file__).resolve().parent
OUTPUT = FORMAL / ".tmp"
TLA_TOOLS_URL = "https://github.com/tlaplus/tlaplus/releases/download/v1.8.0/tla2tools.jar"
TLA_TOOLS_SHA256 = "05d7411488abe0abaa2a9f6c8cbb2a1cfa5003e25775b3b8e4c80999bb32f63e"
CHART_STATE_LIMIT = 40
DOCUMENTATION = FORMAL.parents[1] / "docs" / "develop" / "formal-models.md"


def main() -> int:
	parser = argparse.ArgumentParser(
		description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter
	)
	commands = parser.add_subparsers(dest="command", required=True)
	check = commands.add_parser("check", help="Run TLC on each config and fail on a broken invariant.")
	check.add_argument("models", nargs="*", help="Model names. Default: every model.")
	check.add_argument("--quick", action="store_true", help="Skip configs whose name ends in Full.")
	chart = commands.add_parser("chart", help="Write a state chart as Graphviz and SVG.")
	chart.add_argument("config", help="A config name, such as MigrationLiveness. Use a small config.")
	chart.add_argument("--view", nargs="+", default=["pc"], help="Variables that define a chart state.")
	documentation = commands.add_parser(
		"docs", help="Rebuild the Mermaid charts in docs/develop/formal-models.md."
	)
	documentation.add_argument(
		"--check", action="store_true", help="Fail when a chart is stale, and change nothing."
	)
	arguments = parser.parse_args()

	if arguments.command == "check":
		return check_models(arguments.models, arguments.quick)
	if arguments.command == "docs":
		return update_documentation(arguments.check)
	return draw_chart(arguments.config, arguments.view)


def check_models(models: list[str], quick: bool) -> int:
	configs = [
		config
		for config in sorted(FORMAL.glob("*.cfg"))
		if (not models or model_of(config) in models) and not (quick and config.stem.endswith("Full"))
	]
	if not configs:
		print(f"No config matches {models}", file=sys.stderr)
		return 2

	failed = 0
	for config in configs:
		started = time.monotonic()
		result = run_tlc(config)
		seconds = time.monotonic() - started
		states = re.search(r"([\d,]+) distinct states found", result.stdout)
		if result.returncode == 0:
			print(f"pass  {config.stem:32} {states.group(1) if states else '?':>12} states  {seconds:6.0f}s")
			continue
		failed += 1
		print(f"FAIL  {config.stem:32} {seconds:6.0f}s")
		print(failure_summary(result.stdout), file=sys.stderr)
	return 1 if failed else 0


def draw_chart(config_name: str, view: list[str]) -> int:
	chart = state_chart(config_name, view)
	if chart is None:
		return 1

	print(chart.as_text())
	chart_path = OUTPUT / config_name / "chart.dot"
	chart_path.write_text(chart.as_graphviz())
	print(f"Wrote {chart_path}")
	if shutil.which("dot"):
		subprocess.run(
			["dot", "-Tsvg", str(chart_path), "-o", str(chart_path.with_suffix(".svg"))], check=True
		)
		print(f"Wrote {chart_path.with_suffix('.svg')}")
	return 0


def update_documentation(check: bool) -> int:
	"""Rebuild each Mermaid chart between <!-- tlc-chart Config view... --> and <!-- /tlc-chart --> markers."""
	text = DOCUMENTATION.read_text()
	marker = re.compile(r"(<!-- tlc-chart (\w+) ([\w ]+) -->\n).*?(<!-- /tlc-chart -->)", flags=re.DOTALL)
	failed = False

	def rebuild(match: re.Match) -> str:
		nonlocal failed
		chart = state_chart(match.group(2), match.group(3).split())
		if chart is None:
			failed = True
			return match.group(0)
		return f"{match.group(1)}```mermaid\n{chart.as_mermaid()}```\n{match.group(4)}"

	updated = marker.sub(rebuild, text)
	if failed:
		return 1
	if updated == text:
		print(f"{DOCUMENTATION.name} charts are current")
		return 0
	if check:
		print(f"{DOCUMENTATION} has stale charts. Run: python3 formal/tlc.py docs", file=sys.stderr)
		return 1
	DOCUMENTATION.write_text(updated)
	print(f"Updated {DOCUMENTATION}")
	return 0


def run_tlc(config: Path, extra: list[str] | None = None) -> subprocess.CompletedProcess:
	"""Translate the PlusCal of a copy of the model, so the checked-in file keeps only the algorithm."""
	work = OUTPUT / config.stem
	shutil.rmtree(work, ignore_errors=True)
	work.mkdir(parents=True)
	model = work / f"{model_of(config)}.tla"
	shutil.copy(FORMAL / model.name, model)
	shutil.copy(config, work / config.name)

	jar = tla_tools()
	translation = subprocess.run(
		["java", "-cp", jar, "pcal.trans", "-nocfg", str(model)], capture_output=True, text=True
	)
	if translation.returncode != 0:
		return translation
	command = [
		"java",
		"-XX:+UseParallelGC",
		"-cp",
		jar,
		"tlc2.TLC",
		"-config",
		str(work / config.name),
		"-workers",
		"auto",
		"-metadir",
		str(work / "states"),
		"-cleanup",
		*(extra or []),
		str(model),
	]
	return subprocess.run(command, capture_output=True, text=True, cwd=work)


def tla_tools() -> str:
	if os.environ.get("TLA2TOOLS"):
		return os.environ["TLA2TOOLS"]
	jar = OUTPUT / "tla2tools.jar"
	if not jar.exists():
		OUTPUT.mkdir(parents=True, exist_ok=True)
		download = jar.with_suffix(".download")
		urllib.request.urlretrieve(TLA_TOOLS_URL, download)
		digest = hashlib.sha256(download.read_bytes()).hexdigest()
		if digest != TLA_TOOLS_SHA256:
			download.unlink()
			raise SystemExit(f"{TLA_TOOLS_URL} has SHA-256 {digest}, want {TLA_TOOLS_SHA256}")
		download.rename(jar)
	return str(jar)


def model_of(config: Path) -> str:
	"""WakeAdmissionCreates.cfg belongs to the longest model name it starts with: WakeAdmission."""
	models = sorted((path.stem for path in FORMAL.glob("*.tla")), key=len, reverse=True)
	return next(name for name in models if config.stem.startswith(name))


def failure_summary(output: str) -> str:
	"""The broken property and the action names of the shortest trace."""
	lines = [line for line in output.splitlines() if re.search(r"Error|violated|Deadlock|Temporal", line)][:3]
	actions = re.findall(r"^State \d+: <(\w+)", output, flags=re.MULTILINE)
	if actions:
		lines.append("Trace: Initial -> " + " -> ".join(actions))
	return "\n".join(lines) or output[-3000:]


def parse_state_graph(text: str) -> tuple[dict[str, dict[str, str]], set[str], list[tuple[str, str, str]]]:
	"""Read TLC's -dump dot output. A node label lists one "/\\ name = value" line per variable."""
	states = {}
	for node, label in re.findall(r'^(-?\d+) \[label="((?:[^"\\]|\\.)*)"', text, flags=re.MULTILINE):
		lines = label.replace('\\"', '"').split("\\n")
		variables, name = {}, None
		for line in lines:
			if line.startswith("/\\\\ "):
				name, _, value = line[4:].partition(" = ")
				variables[name] = value
			elif name:
				variables[name] += " " + line.strip()
		states[node] = variables
	initial = set(re.findall(r"^(-?\d+) \[label=.*style = filled\]$", text, flags=re.MULTILINE))
	edges = re.findall(r'^(-?\d+) -> (-?\d+) \[label="(\w+)', text, flags=re.MULTILINE)
	return states, initial, edges


class StateChart:
	"""The state graph that TLC found, with states merged when they agree on the view variables."""

	def __init__(self, labels: list[str], initial: set[str], transitions: dict[tuple[str, str], set[str]]):
		self.labels = labels
		self.initial = initial
		self.transitions = transitions

	def as_text(self) -> str:
		return "\n".join(
			f"{source:40} -> {target:40} {', '.join(sorted(actions))}"
			for (source, target), actions in sorted(self.transitions.items())
		)

	def as_graphviz(self) -> str:
		names = {label: f"s{index}" for index, label in enumerate(self.labels)}
		lines = [
			"digraph chart {",
			"  rankdir=LR;",
			'  node [shape=box, style=rounded, fontname="monospace"];',
		]
		lines += [f'  {names[label]} [label="{label}"];' for label in self.labels]
		lines += [
			f'  {names[source]} -> {names[target]} [label="{", ".join(sorted(actions))}"];'
			for (source, target), actions in sorted(self.transitions.items())
		]
		return "\n".join([*lines, "}"]) + "\n"

	def as_mermaid(self) -> str:
		names = {label: f"s{index}" for index, label in enumerate(self.labels)}
		sources = {source for source, _ in self.transitions}
		lines = ["stateDiagram-v2"]
		lines += [f'  state "{label}" as {names[label]}' for label in self.labels]
		lines += [f"  [*] --> {names[label]}" for label in sorted(self.initial)]
		lines += [
			f"  {names[source]} --> {names[target]} : {', '.join(sorted(actions))}"
			for (source, target), actions in sorted(self.transitions.items())
		]
		lines += [f"  {names[label]} --> [*]" for label in self.labels if label not in sources]
		return "\n".join(lines) + "\n"


def state_chart(config_name: str, view: list[str]) -> StateChart | None:
	graph = OUTPUT / config_name / "states.dot"
	result = run_tlc(FORMAL / f"{config_name}.cfg", ["-dump", "dot,actionlabels", str(graph)])
	if not graph.exists():
		print(failure_summary(result.stdout), file=sys.stderr)
		return None

	states, initial, edges = parse_state_graph(graph.read_text())
	key = {
		node: ", ".join(f"{name}={values.get(name, '?')}".replace('"', "") for name in view)
		for node, values in states.items()
	}
	labels = sorted(set(key.values()))
	if len(labels) > CHART_STATE_LIMIT:
		print(f"{len(labels)} chart states. Use fewer view variables, or a smaller config.", file=sys.stderr)
		return None

	transitions = collections.defaultdict(set)
	for source, target, action in edges:
		if source in key and target in key and key[source] != key[target]:
			transitions[(key[source], key[target])].add(action)
	return StateChart(labels, {key[node] for node in initial if node in key}, dict(transitions))


if __name__ == "__main__":
	sys.exit(main())
