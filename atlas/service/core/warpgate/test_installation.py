from __future__ import annotations

from datetime import UTC, datetime, timedelta
from types import SimpleNamespace
from unittest.mock import Mock, patch

from frappe.tests import UnitTestCase

from atlas.service.core.warpgate.client import WarpgateError
from atlas.service.core.warpgate.installation import WarpgateTokenManager

INSTALLATION_MODULE = "atlas.service.core.warpgate.installation"


def expiry_in(days: int) -> str:
	return (datetime.now(UTC) + timedelta(days=days)).isoformat().replace("+00:00", "Z")


class TestWarpgateTokenManager(UnitTestCase):
	def run_manager(self, client: Mock, action: str, token_id: str = "held") -> None:
		settings = SimpleNamespace(warpgate_api_token_id=token_id)
		with patch(f"{INSTALLATION_MODULE}.WarpgateClient.from_settings", return_value=client):
			getattr(WarpgateTokenManager(settings), action)()

	def test_a_token_far_from_expiry_passes_and_other_tokens_go(self) -> None:
		client = Mock()
		client.list_api_tokens.return_value = [
			{"id": "held", "expiry": expiry_in(200)},
			{"id": "old", "expiry": expiry_in(10)},
		]

		self.run_manager(client, "check")

		client.delete_api_token.assert_called_once_with("old")

	def test_a_token_near_expiry_asks_for_a_setup_run(self) -> None:
		client = Mock()
		client.list_api_tokens.return_value = [{"id": "held", "expiry": expiry_in(10)}]

		with self.assertRaisesRegex(WarpgateError, "expires on .* Run atlas-vm setup again"):
			self.run_manager(client, "check")
		client.delete_api_token.assert_not_called()

	def test_cleanup_keeps_the_stored_token_not_the_newest(self) -> None:
		client = Mock()
		client.list_api_tokens.return_value = [
			{"id": "held", "expiry": expiry_in(300)},
			{"id": "lost", "expiry": expiry_in(365)},
		]

		self.run_manager(client, "delete_other_tokens")

		client.delete_api_token.assert_called_once_with("lost")

	def test_cleanup_without_a_stored_token_id_deletes_nothing(self) -> None:
		client = Mock()

		with self.assertRaisesRegex(WarpgateError, "API Token ID"):
			self.run_manager(client, "delete_other_tokens", token_id="")
		client.delete_api_token.assert_not_called()

	def test_an_expired_token_asks_for_a_setup_run(self) -> None:
		client = Mock()
		client.list_api_tokens.side_effect = WarpgateError("returned 401")

		with self.assertRaisesRegex(WarpgateError, "Run atlas-vm setup again"):
			self.run_manager(client, "check")

	def test_an_unknown_token_id_asks_for_a_setup_run(self) -> None:
		client = Mock()
		client.list_api_tokens.return_value = [{"id": "other", "expiry": expiry_in(200)}]

		with self.assertRaisesRegex(WarpgateError, "Run atlas-vm setup again"):
			self.run_manager(client, "check", token_id="")
