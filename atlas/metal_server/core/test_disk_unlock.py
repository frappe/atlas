from unittest.mock import Mock, patch

import frappe
from frappe.tests import UnitTestCase

from atlas.metal_server.core.disk_unlock import DiskUnlock, DiskUnlockError


class TestDiskUnlock(UnitTestCase):
	def setUp(self) -> None:
		frappe.cache.delete_value(DiskUnlock(self._server("Running")).failure_key)

	def tearDown(self) -> None:
		frappe.cache.delete_value(DiskUnlock(self._server("Running")).failure_key)

	def test_a_retired_server_never_gets_its_key(self) -> None:
		for status in ("Stopped", "Deleted", "Failed"):
			with (
				self.subTest(status=status),
				patch("atlas.metal_server.core.disk_unlock.MetalClient") as client,
			):
				DiskUnlock(self._server(status)).run()
				client.assert_not_called()

	def test_a_failed_unlock_logs_once_and_waits_before_the_next_try(self) -> None:
		client = Mock()
		client.get_disk_encryption.return_value = {}
		unlock = DiskUnlock(self._server("Running"))

		with (
			patch("atlas.metal_server.core.disk_unlock.MetalClient", return_value=client),
			patch.object(unlock, "decrypt_key_envelope", side_effect=DiskUnlockError("KMS refused")),
			patch("atlas.metal_server.core.disk_unlock.frappe.log_error") as log_error,
			patch("atlas.metal_server.core.disk_unlock.frappe.enqueue_doc") as enqueue_doc,
		):
			unlock.run()
			unlock.enqueue()

		client.unlock_disk.assert_not_called()
		log_error.assert_called_once()
		enqueue_doc.assert_not_called()

	def test_the_kms_copy_of_another_server_is_never_sent(self) -> None:
		self.assertEqual(self._decrypt_envelope_of("server-1"), self._envelope("server-1"))
		for host in ("retired-server", None):
			with self.subTest(host=host), self.assertRaises(DiskUnlockError):
				self._decrypt_envelope_of(host)

	def _server(self, status: str) -> Mock:
		server = Mock(status=status)
		server.name = "server-1"
		return server

	def _envelope(self, host: str | None) -> bytes:
		return frappe.as_json({"version": 1, "host": host, "pool_guid": "1", "key": "a2V5"}).encode()

	def _decrypt_envelope_of(self, host: str | None) -> bytes:
		"""Decrypt a KMS copy that names host, for server-1."""
		kms = Mock()
		kms.decrypt.return_value = {"Plaintext": self._envelope(host)}
		encryption = {
			"kms_key_arn": "arn:aws:kms:eu-west-1:000000000000:key/test",
			"kms_ciphertext": "Y2lwaGVy",
		}
		with (
			patch("atlas.metal_server.core.disk_unlock.frappe.get_single", return_value=Mock()),
			patch("atlas.metal_server.core.disk_unlock.boto3.client", return_value=kms),
		):
			return DiskUnlock(self._server("Running")).decrypt_key_envelope(encryption)
