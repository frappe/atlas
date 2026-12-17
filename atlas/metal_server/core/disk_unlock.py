from __future__ import annotations

import base64
import binascii
import json
import os
from typing import TYPE_CHECKING

import boto3
import frappe
from botocore.exceptions import BotoCoreError, ClientError
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding
from frappe import _

from atlas.vm.core.metal_client import MetalClient, MetalClientError

if TYPE_CHECKING:
	from atlas.metal_server.doctype.metal_server.metal_server import MetalServer

# A locked host reports itself at each sync, so a failed unlock waits this long before the next try.
UNLOCK_FAILURE_REPEAT_SECONDS = 3600


class DiskUnlockError(Exception):
	"""Report a host data key that Atlas cannot decrypt."""


class DiskUnlock:
	"""Unlock the encrypted data of one locked host through KMS."""

	def __init__(self, server: MetalServer) -> None:
		self.server = server

	def enqueue(self) -> None:
		"""Queue the unlock before other jobs, unless an unlock failed within the hour."""
		if frappe.cache.get_value(self.failure_key):
			return
		frappe.enqueue_doc(
			"Metal Server",
			self.server.name,
			"unlock_disk",
			queue="default",
			timeout=60,
			at_front=True,
			job_id=f"atlas||disk-unlock||{self.server.name}",
			deduplicate=True,
			enqueue_after_commit=True,
		)

	def run(self) -> None:
		"""Decrypt the KMS copy of a Running host's data key, and send the key to the host."""
		# Atlas syncs only Running servers. A retired server never gets its key back.
		if self.server.status != "Running":
			return

		# The sync got disk_locked, so metald waits for the key even when its keys are loaded but not mounted.
		client = MetalClient(self.server)
		try:
			client.unlock_disk(self.decrypt_key_envelope(client.get_disk_encryption()))
		except MetalClientError, DiskUnlockError:
			frappe.cache.set_value(self.failure_key, 1, expires_in_sec=UNLOCK_FAILURE_REPEAT_SECONDS)
			frappe.log_error(
				frappe.get_traceback(), f"Could not unlock the data of Server {self.server.name}"
			)

	def decrypt_key_envelope(self, encryption: dict) -> bytes:
		"""Decrypt the host's KMS copy, and check that it is the copy of this server.
		A host could send the copy of a retired server, which must never get its key back."""
		key_arn = encryption.get("kms_key_arn")
		ciphertext = encryption.get("kms_ciphertext")
		if not isinstance(key_arn, str) or not key_arn.startswith("arn:") or not isinstance(ciphertext, str):
			raise DiskUnlockError("The host has no KMS copy of its data key")

		settings = frappe.get_single("Atlas Settings")
		kms_key = KMSKey(
			key_arn,
			settings.disk_encryption_access_key_id,
			settings.get_password("disk_encryption_secret_access_key", raise_exception=False),
		)
		try:
			# Never log the plaintext: it holds the key.
			plaintext = kms_key.decrypt(base64.b64decode(ciphertext, validate=True))
		except (binascii.Error, BotoCoreError, ClientError) as error:
			raise DiskUnlockError(f"KMS could not decrypt the data key with {key_arn}") from error

		try:
			host = json.loads(plaintext).get("host")
		except ValueError, AttributeError:
			host = None
		if host != self.server.name:
			raise DiskUnlockError(f"Server {self.server.name} sent the KMS copy of another server")
		return plaintext

	@property
	def failure_key(self) -> str:
		return f"atlas:disk-unlock-failure:{self.server.name}"


class KMSKey:
	"""An asymmetric KMS key, used with an access key that can decrypt with it."""

	def __init__(self, key_arn: str, access_key_id: str, secret_access_key: str) -> None:
		self.key_arn = key_arn
		self.access_key_id = access_key_id
		self.secret_access_key = secret_access_key

	def check_access(self, public_key: str) -> None:
		"""Encrypt a random value with the public key, and decrypt it with KMS and the access key.
		This proves that the access key has kms:Decrypt and that the public key belongs to the KMS key."""
		try:
			ciphertext = serialization.load_der_public_key(
				base64.b64decode(public_key, validate=True)
			).encrypt(
				os.urandom(32),
				padding.OAEP(mgf=padding.MGF1(hashes.SHA256()), algorithm=hashes.SHA256(), label=None),
			)
			self.decrypt(ciphertext)
		except (ValueError, AttributeError, BotoCoreError, ClientError) as error:
			frappe.throw(
				_("KMS could not decrypt a test value with {0}: {1}").format(self.key_arn, str(error))
			)

	def decrypt(self, ciphertext: bytes) -> bytes:
		client = boto3.client(
			"kms",
			region_name=self.key_arn.split(":")[3],
			aws_access_key_id=self.access_key_id,
			aws_secret_access_key=self.secret_access_key,
		)
		return client.decrypt(
			CiphertextBlob=ciphertext, KeyId=self.key_arn, EncryptionAlgorithm="RSAES_OAEP_SHA_256"
		)["Plaintext"]
