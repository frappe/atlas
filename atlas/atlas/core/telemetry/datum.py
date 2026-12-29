from __future__ import annotations

from datetime import UTC, datetime, timedelta
from zoneinfo import ZoneInfo

import frappe
import requests
from frappe.utils import get_system_timezone

from atlas.atlas.core.telemetry.collectors import AtlasGauges
from atlas.atlas.core.telemetry.events import read_counters, restore_observations, take_observations
from atlas.auth.issuer import TOKEN_LIFETIME, issue_token

# The most samples, or log lines, Datum accepts in one request.
MAXIMUM_BATCH = 10_000
REQUEST_TIMEOUT_SECONDS = 10

# A host token outlives a few missed daily renewals. Datum has no revocation list.
HOST_TOKEN_LIFETIME = timedelta(days=7)


def get_datum_url() -> str | None:
	"""Return the regional Datum base URL from site config, or None when telemetry is off."""
	url = frappe.conf.get("datum_url")
	return url.rstrip("/") if url else None


def issue_datum_token(resource_id: str, lifetime: timedelta = TOKEN_LIFETIME) -> str:
	"""Return a write token for one machine. Datum stamps every row with its resource_id."""
	settings = frappe.get_cached_doc("Atlas Settings")
	return issue_token(
		settings,
		audience=settings.datum_audience_id,
		subject=resource_id,
		scope="datum",
		resource_id=resource_id,
		access=["write"],
		lifetime=lifetime,
	)


# The ID of the Atlas site in the Beacon resource list. Each Datum serves one region, so it needs no region.
ATLAS_RESOURCE_ID = "atlas"


def publish_metrics() -> None:
	"""Push Atlas gauges, counters, and pending observations to Datum. Runs every minute."""
	url = get_datum_url()
	if not url:
		return

	token = issue_datum_token(ATLAS_RESOURCE_ID)
	timestamp = datetime.now(UTC).isoformat()
	samples = AtlasGauges(timestamp).collect() + read_counters(timestamp)
	observations = take_observations()
	try:
		send_samples(url, token, samples + observations)
	except requests.RequestException as error:
		restore_observations(observations)
		frappe.logger("atlas.telemetry").warning(f"Datum push failed: {error}")


def send_samples(url: str, token: str, samples: list[dict]) -> None:
	"""Send samples to Datum in bounded batches."""
	send_batches(f"{url}/v1/ingest", token, "samples", samples)


def send_log_lines(url: str, token: str, lines: list[dict]) -> None:
	"""Send log lines to Datum in bounded batches."""
	send_batches(f"{url}/v1/logs/ingest", token, "lines", lines)


def to_utc(moment: datetime) -> datetime:
	"""Convert a Frappe time, which is in the time zone of the site."""
	return moment.replace(tzinfo=ZoneInfo(get_system_timezone())).astimezone(UTC)


def send_batches(url: str, token: str, key: str, items: list[dict]) -> None:
	"""Post bounded batches, stopping on the first failure."""
	with requests.Session() as session:
		session.headers["Authorization"] = f"Bearer {token}"
		for start in range(0, len(items), MAXIMUM_BATCH):
			response = session.post(
				url, json={key: items[start : start + MAXIMUM_BATCH]}, timeout=REQUEST_TIMEOUT_SECONDS
			)
			response.raise_for_status()
