from __future__ import annotations

import os
import re
import shlex
from collections.abc import Iterator
from dataclasses import dataclass

import frappe
from frappe import _


@dataclass(frozen=True)
class ReadOnlyProgram:
	"""The options and words that a read-only program accepts. Atlas refuses every other option."""

	flags: frozenset[str] = frozenset()
	value_flags: frozenset[str] = frozenset()
	subcommands: frozenset[str] | None = None
	verbs: frozenset[str] | None = None
	takes_words: bool = True
	refused_words: frozenset[str] = frozenset()
	reads_files: bool = False
	pattern_first: bool = False

	def validate(self, program: str, arguments: list[str]) -> None:
		words = self.get_words(program, arguments)
		if self.subcommands is not None and words:
			_require_word(program, words.pop(0), self.subcommands)
		if self.verbs is not None and words:
			_require_word(program, words.pop(0), self.verbs)
		if words and not self.takes_words:
			frappe.throw(_("{0} accepts only options. {1} is not allowed.").format(program, words[0]))
		for word in words:
			if word in self.refused_words:
				frappe.throw(_("{0} is not allowed with {1}.").format(word, program))
		if self.reads_files:
			self.validate_files(program, words[1:] if self.pattern_first else words)

	def validate_files(self, program: str, paths: list[str]) -> None:
		"""Refuse a file outside the readable paths. Opening a device or a key file is never read-only."""
		for path in paths:
			normal_path = os.path.normpath(path)
			is_readable = (
				normal_path in READABLE_FILES
				or normal_path.startswith(READABLE_DIRECTORIES)
				or READABLE_PROCESS_FILE.fullmatch(normal_path)
			)
			if not is_readable or ".." in path.split("/") or HIDDEN_PATH_PARTS & set(normal_path.split("/")):
				frappe.throw(
					_("{0} cannot read {1}. Read only logs, /proc and a few /sys and /etc files.").format(
						program, path
					)
				)

	def get_words(self, program: str, arguments: list[str]) -> list[str]:
		"""Check each option and return the other words in order."""
		words: list[str] = []
		remaining = iter(arguments)
		for argument in remaining:
			if argument in self.flags:
				continue
			if argument.startswith("--"):
				self.validate_long_option(program, argument, remaining)
			elif argument.startswith("-") and len(argument) > 1:
				self.validate_short_options(program, argument, remaining)
			elif argument.startswith("+"):
				_refuse_option(program, argument)
			else:
				words.append(argument)
		return words

	def validate_long_option(self, program: str, argument: str, remaining: Iterator[str]) -> None:
		name, has_value, _value = argument.partition("=")
		if name not in self.value_flags:
			_refuse_option(program, argument)
		if not has_value:
			_take_value(program, name, remaining)

	def validate_short_options(self, program: str, argument: str, remaining: Iterator[str]) -> None:
		"""Check a cluster such as `-eo`. A value option takes the rest of the cluster or the next word."""
		for index, letter in enumerate(argument[1:], start=1):
			option = f"-{letter}"
			if option in self.value_flags:
				if index == len(argument) - 1:
					_take_value(program, option, remaining)
				return
			if option not in self.flags:
				_refuse_option(program, option)


def _program(
	flags: str = "", value_flags: str = "", subcommands: str | None = None, **options
) -> ReadOnlyProgram:
	return ReadOnlyProgram(
		flags=frozenset(flags.split()),
		value_flags=frozenset(value_flags.split()),
		subcommands=None if subcommands is None else frozenset(subcommands.split()),
		**options,
	)


# Only the options listed here pass. Leave out an option that writes, deletes, follows, reads
# a batch file, runs another program, or connects to another host.
READ_ONLY_PROGRAMS: dict[str, ReadOnlyProgram] = {
	"cat": _program("-n", reads_files=True),
	"column": _program("-t", "-s", reads_files=True),
	"cut": _program("", "-d -f -c", reads_files=True),
	"df": _program("-h -T -i -k", takes_words=False),
	"dmesg": _program("-T -k -x", "-l --level", takes_words=False),
	"du": _program("-s -h -x -c", "-d --max-depth"),
	"free": _program("-m -g -h -w -t", takes_words=False),
	"grep": _program("-i -v -c -n -E -F -w -l -h -H -o -a", "-m -A -B -C", reads_files=True, pattern_first=True),
	"head": _program("-q", "-n -c", reads_files=True),
	"iostat": _program("-x -z -d -c -m -k -y -t"),
	"journalctl": _program("-k -b -r -x -q -a --no-pager --utc --no-hostname", "-u --unit -n --lines -p --priority -S --since -U --until -o --output -g --grep -t --identifier", takes_words=False),
	"ls": _program("-l -a -h -t -r -S -d -1 -i"),
	"lsblk": _program("-b -J -a", takes_words=False),
	"lscpu": _program(takes_words=False),
	"lsof": _program("-n -P -t -i", "-p -u -c"),
	"mpstat": _program("", "-P"),
	"nproc": _program("--all", takes_words=False),
	"ps": _program("-e -f -A -l -L -H -w", "-o -p -u -C --sort", takes_words=False),
	"sort": _program("-n -r -h -u", "-k -t", reads_files=True),
	"ss": _program("-t -u -l -n -p -a -s -x -4 -6 -i -m -e -H -o"),
	"stat": _program("-L -f", "-c --format"),
	"tail": _program("-q", "-n -c", reads_files=True),
	"tr": _program("-d -s -c"),
	"uname": _program("-a -r -m -n -s -v -o", takes_words=False),
	"uptime": _program("-p -s", takes_words=False),
	"vmstat": _program("-s -w -a -d -t", "-S"),
	"wc": _program("-l -c -w -m -L", reads_files=True),
	"zgrep": _program("-i -v -c -n -E -F -w -l -h -H -o -a", "-m -A -B -C", reads_files=True, pattern_first=True),
	"ip": _program("-4 -6 -br -brief -d -details -j -json -s -stats -p -pretty", "", "address addr link route neigh rule netns", verbs=frozenset({"show", "list", "ls", "get"})),
	"nft": _program("-a -j -n -s", "", "list"),
	"systemctl": _program("-a --all -l --full -q --quiet --failed --no-pager --plain --no-legend", "-t --type --state -p --property -n --lines -o --output", "status show cat is-active is-enabled is-failed list-units list-timers"),
	"wg": _program("", "", "show", refused_words=frozenset({"dump", "preshared-keys", "private-key"})),
	"zfs": _program("-H -p -r", "-o -t -d -s", "list get"),
	"zpool": _program("-x -v -H -p -L -P -g -y", "-o", "list status iostat get"),
}  # fmt: skip

READABLE_DIRECTORIES = (
	"/var/log/",
	"/proc/sys/",
	"/proc/net/",
	"/proc/pressure/",
	"/sys/fs/cgroup/",
	"/sys/class/net/",
	"/sys/block/",
)
READABLE_PROCESS_FILE = re.compile(r"/proc/((self|\d+)/)?[a-z_]+")
READABLE_FILES = frozenset(
	{"/etc/os-release", "/etc/hostname", "/etc/hosts", "/etc/resolv.conf", "/etc/fstab"}
)
# Path parts that lead to another root, a device, process memory, an environment or the journal sealing key.
HIDDEN_PATH_PARTS = frozenset(
	{"cwd", "device", "environ", "fd", "fss", "kcore", "kmem", "kmsg", "map_files", "mem", "pagemap", "root"}
)

# Letters, digits, spaces, quotes and a few marks. This refuses comments, newlines, globs,
# escapes, expansion and redirection, so bash reads the command as the parser does.
ALLOWED_TEXT = re.compile(r"[A-Za-z0-9 _./,:=@+%^'\"|;&-]+")
OPTION = re.compile(r"-[A-Za-z-]")
SEPARATORS = frozenset({";", "&&", "||", "|"})
SECRET_PATH = re.compile(
	r"shadow|\.ssh/|etc/ssh/|etc/wireguard|etc/metal|private|\.key\b|_key\b|\.pem\b|environ|\.env\b|credential|secret",
	re.IGNORECASE,
)


def validate_read_only_command(command: str) -> None:
	"""Refuse a command unless each part runs an allowed program with allowed options."""
	if not command.strip():
		frappe.throw(_("The command is empty."))
	if not ALLOWED_TEXT.fullmatch(command):
		frappe.throw(
			_("Use only letters, digits, spaces, quotes and these marks: {0}").format(
				"- _ . / , : = @ + % ^ | ; &"
			)
		)

	_validate_quotes(command)
	for words in _split_commands(command):
		_validate_words(words)


def _validate_quotes(command: str) -> None:
	"""Refuse ;, | and & inside quotes. shlex drops the quotes, so it would read them as separators."""
	quote = None
	for character in command:
		if quote and character in ";|&":
			frappe.throw(_("{0} is not allowed inside quotes.").format(character))
		if character == quote:
			quote = None
		elif quote is None and character in "'\"":
			quote = character


def _split_commands(command: str) -> list[list[str]]:
	lexer = shlex.shlex(command, posix=True, punctuation_chars=True)
	lexer.whitespace_split = True
	commands: list[list[str]] = [[]]
	try:
		for token in lexer:
			if token in SEPARATORS:
				commands.append([])
			elif set(token) <= set(";|&"):
				frappe.throw(_("{0} is not allowed. Use only ;, &&, || and |.").format(token))
			else:
				commands[-1].append(token)
	except ValueError as error:
		frappe.throw(_("The command cannot be parsed: {0}").format(str(error)))
	return [words for words in commands if words]


def _validate_words(words: list[str]) -> None:
	program, arguments = words[0], words[1:]
	if program not in READ_ONLY_PROGRAMS:
		frappe.throw(_("{0} is not a read-only program.").format(program))

	for argument in arguments:
		if SECRET_PATH.search(argument) or SECRET_PATH.search(os.path.normpath(argument)):
			frappe.throw(_("{0} can hold a secret. It is not allowed.").format(argument))
	READ_ONLY_PROGRAMS[program].validate(program, arguments)


def _require_word(program: str, word: str, allowed: frozenset[str]) -> None:
	if word not in allowed:
		frappe.throw(
			_("Only these {0} words are allowed here: {1}.").format(program, ", ".join(sorted(allowed)))
		)


def _take_value(program: str, option: str, remaining: Iterator[str]) -> None:
	"""Take the value of an option from the next word. Refuse an option there, because some programs make the value optional."""
	value = next(remaining, None)
	if value is None or OPTION.match(value):
		frappe.throw(_("{0} {1} needs a value.").format(program, option))


def _refuse_option(program: str, option: str) -> None:
	frappe.throw(_("The option {0} is not allowed with {1}.").format(option, program))
