from __future__ import annotations

import os
import re
from collections import Counter
from collections.abc import Iterator
from datetime import UTC, datetime, timedelta
from pathlib import Path

import frappe
import requests
from frappe.utils import convert_utc_to_system_timezone, get_bench_path, get_datetime, now_datetime
from frappe.utils.file_lock import LockTimeoutError
from frappe.utils.synchronization import filelock

from atlas.atlas.core.telemetry.collectors import SECURITY_EVENTS_CURSOR_KEY
from atlas.atlas.core.telemetry.datum import (
	ATLAS_RESOURCE_ID,
	get_datum_url,
	issue_datum_token,
	send_log_lines,
	to_utc,
)

# A record gets its time before its transaction commits, so the newest records are left for the next run.
COMMIT_DELAY = timedelta(seconds=30)
MAXIMUM_PERIOD = timedelta(minutes=10)

# '<address> [<time>] "<method> <path>" <status> ...', the access log format of Pilot. The path has no query.
ACCESS_LINE = re.compile(r'^(\S+) \[([^\]]+)\] "(\S+) (.*?)" (\d{3}) ')
ACCESS_LOG_TAIL_BYTES = 32 * 1024 * 1024
MAXIMUM_REQUEST_EVENTS = 10_000

# Datum refuses the whole batch for one longer message. A console on many hosts has a long target.
MAXIMUM_MESSAGE_LENGTH = 8_192


def publish_security_events() -> None:
	"""Send new security events to Datum, with one publisher at a time."""
	url = get_datum_url()
	if not url:
		return

	try:
		with filelock("atlas:telemetry:security-events", timeout=0):
			send_new_security_events(url)
	except LockTimeoutError:
		return


def send_new_security_events(url: str) -> None:
	"""Send the events after the cursor and move it when Datum accepts them."""
	now = now_datetime()
	start = get_datetime(
		frappe.cache.get_value(SECURITY_EVENTS_CURSOR_KEY, generator=lambda: str(now - timedelta(minutes=5)))
	)
	end = min(now - COMMIT_DELAY, start + MAXIMUM_PERIOD)
	if end <= start:
		return

	lines = [*get_record_events(start, end), *get_request_events(start, end)]
	try:
		if lines:
			send_log_lines(url, issue_datum_token(ATLAS_RESOURCE_ID), lines)
	except requests.RequestException as error:
		frappe.logger("atlas.telemetry").warning(f"Datum security event push failed: {error}")
		return
	frappe.cache.set_value(SECURITY_EVENTS_CURSOR_KEY, str(end))


def get_record_events(start: datetime, end: datetime) -> Iterator[dict]:
	"""Return who signed in, ran something on a host, or changed access, from start until before end."""
	for row in get_rows("Activity Log", ["user", "operation", "status", "ip_address"], start, end):
		if row.operation:
			yield to_log_line(row.operation.lower(), row, row.user, status=row.status, address=row.ip_address)

	# A task keeps its `modified` when it ends, so it is read again by its end time.
	for by in ("creation", "ended_at"):
		for row in get_rows("SSH Task", ["target", "status", "script_path"], start, end, by):
			script = os.path.basename(row.script_path or "")
			yield to_log_line("ssh_task", row, row.owner, status=row.status, target=row.target, script=script)

		for row in get_rows("Metal Server Console Log", ["servers", "status"], start, end, by):
			yield to_log_line("metal_console", row, row.owner, status=row.status, target=row.servers)

	for row in get_rows("Console Log", ["type"], start, end):
		yield to_log_line("system_console", row, row.owner, target=row.type)

	yield from get_access_events(start, end)
	yield from get_key_file_events(start, end)


def get_key_file_events(start: datetime, end: datetime) -> Iterator[dict]:
	"""Return a change of the SSH keys that open the user of this bench, which can enter every host."""
	path = Path.home() / ".ssh" / "authorized_keys"
	if not path.exists():
		return

	# A program can set the modification time of a file, but not its change time.
	changed = datetime.fromtimestamp(path.stat().st_ctime, UTC)
	if to_utc(start) <= changed < to_utc(end):
		at = convert_utc_to_system_timezone(changed.replace(tzinfo=None)).replace(tzinfo=None)
		yield to_log_line("ssh_keys_changed", frappe._dict(name=str(at), at=at), target=str(path))


def get_access_events(start: datetime, end: datetime) -> Iterator[dict]:
	"""Return who created, changed or deleted a record that decides who can do what in Atlas."""
	doctypes = (
		"User",
		"Role",
		"Custom DocPerm",
		"Server Script",
		"Client Script",
		"OAuth Client",
		"Webhook",
		"Atlas Instance",
		"Atlas Settings",
	)
	for doctype in doctypes:
		for row in get_rows(doctype, [], start, end):
			target = f"{doctype} {row.name}"
			row.name = f"{target}:{row.at}"
			yield to_log_line("record_created", row, row.owner, target=target)

	yield from get_changed_records(doctypes, start, end)

	for row in get_rows("Deleted Document", ["deleted_doctype", "deleted_name"], start, end):
		if row.deleted_doctype in doctypes:
			target = f"{row.deleted_doctype} {row.deleted_name}"
			yield to_log_line("record_deleted", row, row.owner, target=target)


def get_changed_records(doctypes: tuple[str, ...], start: datetime, end: datetime) -> Iterator[dict]:
	"""Return each Version, and each record that changed without one, such as a new text of a script."""
	versions = [
		row
		for row in get_rows("Version", ["ref_doctype", "docname", "data"], start, end)
		if row.ref_doctype in doctypes
	]
	for row in versions:
		target, fields = f"{row.ref_doctype} {row.docname}", ", ".join(get_changed_fields(row.data))
		yield to_log_line("record_changed", row, row.owner, target=target, fields=fields)

	versioned = {(row.ref_doctype, row.docname) for row in versions}
	for doctype in doctypes:
		for row in get_rows(doctype, ["modified_by"], start, end, by="modified"):
			if row.creation == row.at or (doctype, row.name) in versioned:
				continue
			target = f"{doctype} {row.name}"
			row.name = f"{target}:{row.at}"
			yield to_log_line("record_changed", row, row.modified_by, target=target)


def get_changed_fields(version: str) -> list[str]:
	"""Return the names of the fields that a Version changed. The values stay out."""
	changes = frappe.parse_json(version)
	keys = ("changed", "added", "removed", "row_changed")
	return sorted({row[0] for key in keys for row in changes.get(key) or []})


def get_rows(
	doctype: str, fields: list[str], start: datetime, end: datetime, by: str = "creation"
) -> list[frappe._dict]:
	"""Return the records whose `by` time is in the period, each with that time as `at`."""
	if frappe.get_meta(doctype).issingle:
		if by == "creation":
			return []
		single = frappe.get_doc(doctype)
		modified = get_datetime(single.modified)
		if not modified or not start <= modified < end:
			return []
		return [
			frappe._dict(name=doctype, creation=datetime.min, at=modified, modified_by=single.modified_by)
		]

	rows = frappe.get_all(
		doctype,
		filters=[[by, ">=", str(start)], [by, "<", str(end)]],
		fields=["name", "creation", "owner", f"{by} as at", *fields],
		order_by=f"{by} asc",
	)
	for row in rows:
		row.creation, row.at = get_datetime(row.creation), get_datetime(row.at)
	return rows


def get_request_events(start: datetime, end: datetime) -> list[dict]:
	"""Count the sign-in, Desk and secret requests of each address in each minute, from the web log."""
	requests_by_address = Counter()
	for at, address, method, path, status in read_access_log(to_utc(start), to_utc(end)):
		if kind := get_request_kind(method, path, status):
			requests_by_address[kind, address, int((at - to_utc(start)).total_seconds() // 60)] += 1

	events = []
	for (kind, address, minute), count in requests_by_address.most_common(MAXIMUM_REQUEST_EVENTS):
		at = start + timedelta(minutes=minute)
		row = frappe._dict(name=f"{address}:{at}", at=at)
		events.append(to_log_line(kind, row, address=address, count=str(count)))
	return events


def get_request_kind(method: str, path: str, status: int) -> str | None:
	"""Name a request that matters for security. Other requests, and their addresses, stay on this machine."""
	if method == "POST" and path.endswith("/method/login"):
		return "request_login" if status < 300 else "request_login_failed"
	if status in (401, 403, 429):
		return "request_refused"
	if status >= 300:
		return None

	# Desk refuses a guest, so an answered Desk page shows a signed-in person.
	patterns = {
		"request_password_read": "get_password",
		"request_api_key": "generate_keys",
		"request_desk": "^/(app|desk)(/|$)",
	}
	return next((kind for kind, pattern in patterns.items() if re.search(pattern, path)), None)


def read_access_log(start: datetime, end: datetime) -> Iterator[tuple[datetime, str, str, str, int]]:
	"""Yield the requests of the period from the end of the web log, newest first."""
	path = os.path.join(get_bench_path(), "logs", "nginx-access.log")
	if not os.path.exists(path):
		return
	# The path has no user input.
	# nosemgrep: frappe-security-file-traversal
	with open(path, "rb") as file:
		file.seek(max(0, os.path.getsize(path) - ACCESS_LOG_TAIL_BYTES))
		lines = file.read().splitlines()

	for line in reversed(lines):
		match = ACCESS_LINE.match(line.decode(errors="replace"))
		if not match:
			continue
		address, time, method, url, status = match.groups()
		at = datetime.strptime(time, "%d/%b/%Y:%H:%M:%S %z")
		if at < start:
			return
		if at < end:
			yield at, address, method, url, int(status)


def to_log_line(kind: str, row: frappe._dict, user: str | None = None, **attributes: str | None) -> dict:
	"""Return one Datum log line. A task with a new status, or an event sent again, keeps its `event`."""
	attributes = {"event": f"{kind}:{row.name}", "kind": kind, "user": user, **attributes}
	is_failed = attributes.get("status") == "Failed" or kind in ("request_login_failed", "request_refused")
	subject = attributes.get("target") or attributes.get("address")
	words = [user, kind.replace("_", " "), subject, attributes.get("status")]
	return {
		"ts": to_utc(row.at).isoformat(),
		"product": "atlas",
		"service": "atlas",
		"level": "warning" if is_failed else "info",
		"source": "event",
		"message": " ".join(word for word in words if word)[:MAXIMUM_MESSAGE_LENGTH],
		"attributes": {name: value for name, value in attributes.items() if value},
	}
