from unittest.mock import Mock, patch

import frappe
from frappe.tests import UnitTestCase

from atlas.metal_server.disk_encryption import (
	DiskUnlockError,
	decrypt_key_envelope,
	enqueue_disk_unlock,
	unlock_disk,
	unlock_failure_key,
)


class TestDiskUnlock(UnitTestCase):
	def setUp(self) -> None:
		frappe.cache.delete_value(unlock_failure_key("server-1"))

	def tearDown(self) -> None:
		frappe.cache.delete_value(unlock_failure_key("server-1"))

	def test_a_retired_server_never_gets_its_key(self) -> None:
		for status in ("Stopped", "Deleted", "Failed"):
			with (
				self.subTest(status=status),
				patch("atlas.metal_server.disk_encryption.frappe.get_doc", return_value=Mock(status=status)),
				patch("atlas.metal_server.disk_encryption.MetalClient") as client,
			):
				unlock_disk("server-1")
				client.assert_not_called()

	def test_a_failed_unlock_logs_once_and_waits_before_the_next_try(self) -> None:
		client = Mock()
		client.get_disk_encryption.return_value = {}

		with (
			patch("atlas.metal_server.disk_encryption.frappe.get_doc", return_value=Mock(status="Running")),
			patch("atlas.metal_server.disk_encryption.MetalClient", return_value=client),
			patch(
				"atlas.metal_server.disk_encryption.decrypt_key_envelope",
				side_effect=DiskUnlockError("KMS refused"),
			),
			patch("atlas.metal_server.disk_encryption.frappe.log_error") as log_error,
			patch("atlas.metal_server.disk_encryption.frappe.enqueue") as enqueue,
		):
			unlock_disk("server-1")
			enqueue_disk_unlock("server-1")

		client.unlock_disk.assert_not_called()
		log_error.assert_called_once()
		enqueue.assert_not_called()

	def test_the_kms_copy_of_another_server_is_never_sent(self) -> None:
		self.assertEqual(self._decrypt_envelope_of("server-1"), self._envelope("server-1"))
		for host in ("retired-server", None):
			with self.subTest(host=host), self.assertRaises(DiskUnlockError):
				self._decrypt_envelope_of(host)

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
			patch("atlas.metal_server.disk_encryption.frappe.get_single", return_value=Mock()),
			patch("atlas.metal_server.disk_encryption.boto3.client", return_value=kms),
		):
			return decrypt_key_envelope(encryption, "server-1")
