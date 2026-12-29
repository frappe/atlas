import json
import os
import tempfile
from datetime import datetime, timedelta
from pathlib import Path
from unittest.mock import patch

import frappe
import requests
from frappe.tests import IntegrationTestCase
from frappe.utils import now_datetime

from atlas.atlas.core.telemetry import security_events
from atlas.atlas.core.telemetry.collectors import SECURITY_EVENTS_CURSOR_KEY, AtlasGauges
from atlas.atlas.core.telemetry.security_events import (
	get_record_events,
	get_request_events,
	send_new_security_events,
)


class TestRecordEvents(IntegrationTestCase):
	def setUp(self) -> None:
		self.start = now_datetime()

	def get_events(self, kind: str) -> dict[str, dict]:
		"""Return the events since the test began, by target."""
		lines = get_record_events(self.start, now_datetime() + timedelta(seconds=1))
		return {line["attributes"]["target"]: line for line in lines if line["attributes"]["kind"] == kind}

	def test_a_changed_script_is_reported_without_its_text(self) -> None:
		script = frappe.get_doc(
			doctype="Server Script",
			name="Telemetry test",
			script_type="API",
			api_method="telemetry_test",
			script="pass",
		).insert()
		self.start = now_datetime()
		script.script = "secret_value = 1"
		script.save()

		event = self.get_events("record_changed")["Server Script Telemetry test"]

		self.assertEqual(event["attributes"]["user"], "Administrator")
		self.assertNotIn("secret_value", json.dumps(event))

	def test_an_added_row_names_its_field_without_its_value(self) -> None:
		webhook = frappe.get_doc(
			doctype="Webhook",
			name="Telemetry test",
			webhook_doctype="Role",
			webhook_docevent="on_update",
			request_url="https://webhook.example",
			enabled=0,
		).insert()
		self.start = now_datetime()
		webhook.append("webhook_headers", {"key": "Authorization", "value": "secret_value"})
		webhook.save(ignore_version=False)

		event = self.get_events("record_changed")[f"Webhook {webhook.name}"]

		self.assertIn("webhook_headers", event["attributes"]["fields"])
		self.assertNotIn("secret_value", json.dumps(event))

	def test_two_changes_of_one_record_are_two_events(self) -> None:
		role = frappe.get_doc(doctype="Role", role_name="Telemetry test").insert()
		self.start = now_datetime()
		for desk_access in (0, 1):
			role.desk_access = desk_access
			role.save(ignore_version=False)

		lines = get_record_events(self.start, now_datetime() + timedelta(seconds=1))
		changes = [line for line in lines if line["attributes"].get("target") == "Role Telemetry test"]

		self.assertEqual(len({line["attributes"]["event"] for line in changes}), 2)

	def test_a_record_that_changed_after_the_period_is_still_created_in_it(self) -> None:
		role = frappe.get_doc(doctype="Role", role_name="Telemetry new test").insert()
		later = now_datetime() + timedelta(minutes=1)
		role.db_set("modified", later, update_modified=False)

		self.assertIn("Role Telemetry new test", self.get_events("record_created"))

	def test_changed_ssh_keys_are_sent_once(self) -> None:
		with tempfile.TemporaryDirectory() as home, patch.object(Path, "home", return_value=Path(home)):
			self.assertEqual(self.get_events("ssh_keys_changed"), {})

			keys = Path(home) / ".ssh" / "authorized_keys"
			keys.parent.mkdir()
			keys.write_text("ssh-ed25519 AAAA someone")
			os.utime(keys, (0, 0))

			(event,) = self.get_events("ssh_keys_changed").values()
			self.assertEqual(event["attributes"]["target"], str(keys))
			later = now_datetime() + timedelta(minutes=1)
			self.assertEqual(list(security_events.get_key_file_events(later, later + timedelta(hours=1))), [])

	def test_records_of_two_doctypes_with_one_name_are_two_events(self) -> None:
		frappe.get_doc(doctype="Role", role_name="Telemetry same name").insert()
		frappe.get_doc(
			doctype="Server Script",
			name="Telemetry same name",
			script_type="API",
			api_method="telemetry_same_name",
			script="pass",
		).insert()

		created = self.get_events("record_created").values()
		names = {
			line["attributes"]["event"] for line in created if "same name" in line["attributes"]["target"]
		}
		self.assertEqual(len(names), 2)

	def test_a_task_that_ended_is_sent_with_its_result(self) -> None:
		task = frappe.get_doc(
			doctype="SSH Task", target_type="Metal Server", target="host-1", status="Pending", script="true"
		)
		task.set_new_name()
		task.db_insert()
		self.start = now_datetime()
		task.db_set({"status": "Failed", "ended_at": now_datetime()}, update_modified=False)

		event = self.get_events("ssh_task")["host-1"]

		self.assertEqual(event["attributes"]["status"], "Failed")
		self.assertEqual(event["level"], "warning")


class TestRequestEvents(IntegrationTestCase):
	def test_only_security_requests_of_the_period_are_counted(self) -> None:
		login = '"POST /api/method/login" {status} "atlas.example" 0.010'
		lines = [
			f"203.0.113.1 [14/Oct/2026:10:59:59 +0530] {login.format(status=401)}",
			f"203.0.113.1 [14/Oct/2026:11:00:00 +0530] {login.format(status=401)}",
			f"203.0.113.1 [14/Oct/2026:11:00:10 +0530] {login.format(status=401)}",
			f"203.0.113.2 [14/Oct/2026:11:00:20 +0530] {login.format(status=200)}",
			'203.0.113.3 [14/Oct/2026:11:00:30 +0530] "GET /api/v1/virtual-machines" 200 "atlas.example" 0.010',
			'203.0.113.4 [14/Oct/2026:11:00:40 +0530] "GET /app/user" 200 "atlas.example" 0.010',
			'203.0.113.5 [14/Oct/2026:11:00:50 +0530] "GET /app/user" 301 "atlas.example" 0.010',
			f"203.0.113.1 [14/Oct/2026:11:01:00 +0530] {login.format(status=401)}",
		]
		events = self.get_events(lines, 1)

		counts = {
			(line["attributes"]["kind"], line["attributes"]["address"]): line["attributes"]["count"]
			for line in events
		}
		self.assertEqual(
			counts,
			{
				("request_login_failed", "203.0.113.1"): "2",
				("request_login", "203.0.113.2"): "1",
				("request_desk", "203.0.113.4"): "1",
			},
		)

	def test_a_long_period_counts_each_minute(self) -> None:
		line = '203.0.113.1 [14/Oct/2026:11:{minute}:05 +0530] "POST /api/method/login" 401 "atlas.example" 0.010'
		events = self.get_events(
			[line.format(minute="00"), line.format(minute="19"), line.format(minute="19")], 20
		)

		counts = {event["ts"]: event["attributes"]["count"] for event in events}
		self.assertEqual(counts, {"2026-10-14T05:30:00+00:00": "1", "2026-10-14T05:49:00+00:00": "2"})

	def get_events(self, lines: list[str], minutes: int) -> list[dict]:
		"""Return the request events of the minutes after 11:00, from a web log with these lines."""
		start = datetime(2026, 10, 14, 11)
		with tempfile.TemporaryDirectory() as bench:
			log = Path(bench, "logs", "nginx-access.log")
			log.parent.mkdir()
			log.write_text("\n".join(lines) + "\n")
			with (
				patch.object(security_events, "get_bench_path", return_value=bench),
				self.set_system_timezone("Asia/Kolkata"),
			):
				return get_request_events(start, start + timedelta(minutes=minutes))

	@staticmethod
	def set_system_timezone(name: str):
		return patch("atlas.atlas.core.telemetry.datum.get_system_timezone", return_value=name)


class TestCursor(IntegrationTestCase):
	def test_events_that_datum_refused_are_sent_again(self) -> None:
		created = now_datetime() - timedelta(minutes=2)
		frappe.cache.set_value(SECURITY_EVENTS_CURSOR_KEY, str(created - timedelta(minutes=1)))
		role = frappe.get_doc(doctype="Role", role_name="Telemetry cursor test").insert()
		role.db_set({"creation": created, "modified": created}, update_modified=False)
		sent = []

		with (
			patch.object(security_events, "issue_datum_token", return_value="token"),
			patch.object(security_events, "send_log_lines") as send,
		):
			send.side_effect = requests.ConnectionError
			send_new_security_events("https://datum.example")
			send.side_effect = lambda url, token, lines: sent.append(lines)
			send_new_security_events("https://datum.example")
			send_new_security_events("https://datum.example")

		targets = [line["attributes"].get("target") for lines in sent for line in lines]
		self.assertEqual(targets.count("Role Telemetry cursor test"), 1)

	def test_a_failed_first_push_keeps_its_period(self) -> None:
		frappe.cache.delete_value(SECURITY_EVENTS_CURSOR_KEY)

		with (
			patch.object(security_events, "issue_datum_token", return_value="token"),
			patch.object(security_events, "get_record_events", return_value=[{}]),
			patch.object(security_events, "send_log_lines", side_effect=requests.ConnectionError),
		):
			send_new_security_events("https://datum.example")

		self.assertAlmostEqual(self.get_age(), 5 * 60, delta=5)
		self.assertIsNotNone(frappe.cache.get_value(SECURITY_EVENTS_CURSOR_KEY))

	def test_the_age_grows_until_datum_accepts_the_events(self) -> None:
		frappe.cache.set_value(SECURITY_EVENTS_CURSOR_KEY, str(now_datetime() - timedelta(minutes=20)))

		with (
			patch.object(security_events, "issue_datum_token", return_value="token"),
			patch.object(security_events, "get_record_events", return_value=[{}]),
			patch.object(security_events, "send_log_lines", side_effect=requests.ConnectionError) as send,
		):
			send_new_security_events("https://datum.example")
			self.assertAlmostEqual(self.get_age(), 20 * 60, delta=5)
			send.side_effect = None
			send_new_security_events("https://datum.example")
			self.assertAlmostEqual(self.get_age(), 10 * 60, delta=5)

	def test_a_job_that_never_ran_has_an_age(self) -> None:
		frappe.cache.delete_value(SECURITY_EVENTS_CURSOR_KEY)
		self.get_age()

		self.assertIsNotNone(frappe.cache.get_value(SECURITY_EVENTS_CURSOR_KEY))

	@staticmethod
	def get_age() -> float:
		gauges = AtlasGauges("2026-10-27T12:00:00")
		gauges.add_security_events()
		return gauges.samples[0]["value"]
