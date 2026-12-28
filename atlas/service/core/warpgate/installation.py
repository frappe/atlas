from __future__ import annotations

from datetime import UTC, datetime, timedelta
from typing import TYPE_CHECKING

import frappe

from atlas.service.core.warpgate.client import WarpgateClient, WarpgateError

if TYPE_CHECKING:
	from atlas.atlas.doctype.atlas_settings.atlas_settings import AtlasSettings

EXPIRY_WARNING = timedelta(days=30)


class WarpgateTokenManager:
	"""Keep one working Atlas token in Warpgate and in Atlas Settings.

	Warpgate lets no API token create another one, so only a setup run can issue a new token.
	"""

	def __init__(self, settings: AtlasSettings | None = None) -> None:
		self.settings = settings or frappe.get_single("Atlas Settings")

	def check(self) -> None:
		"""Fail when the stored token does not work or expires soon, so an operator runs setup in time."""
		client = WarpgateClient.from_settings(self.settings)
		if client is None:
			return

		try:
			tokens = {token["id"]: token for token in client.list_api_tokens()}
		except WarpgateError as error:
			raise WarpgateError(
				"The Atlas Warpgate token no longer works. Run atlas-vm setup again to issue a new one."
			) from error
		if self.settings.warpgate_api_token_id not in tokens:
			raise WarpgateError("Warpgate API Token ID does not match a token. Run atlas-vm setup again.")

		self.delete_other_tokens()
		expiry = datetime.fromisoformat(tokens[self.settings.warpgate_api_token_id]["expiry"])
		if expiry <= datetime.now(UTC) + EXPIRY_WARNING:
			raise WarpgateError(
				f"The Atlas Warpgate token expires on {expiry:%Y-%m-%d}. Run atlas-vm setup again to issue a new one."
			)

	def delete_other_tokens(self) -> None:
		"""Delete every atlas token except the stored one, such as one a stopped setup left."""
		client = WarpgateClient.from_settings(self.settings)
		if client is None:
			return
		if not self.settings.warpgate_api_token_id:
			raise WarpgateError(
				"Set Warpgate API Token ID. Without it, Atlas would delete the token it uses."
			)

		for token in client.list_api_tokens():
			if token["id"] != self.settings.warpgate_api_token_id:
				client.delete_api_token(token["id"])


def check_warpgate_token() -> None:
	"""Scheduler entry point."""
	WarpgateTokenManager().check()
