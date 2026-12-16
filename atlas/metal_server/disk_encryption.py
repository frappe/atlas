from __future__ import annotations

import base64
import binascii
import json
import os

import boto3
import frappe
from botocore.exceptions import BotoCoreError, ClientError
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding
from frappe import _

from atlas.vm.core.metal_client import MetalClient, MetalClientError

# A locked host reports itself at each sync, so a failed unlock waits this long before the next try.
UNLOCK_FAILURE_REPEAT_SECONDS = 3600


class DiskUnlockError(Exception):
	"""Report a host data key that Atlas cannot decrypt."""


def enqueue_disk_unlock(server_name: str) -> None:
	"""Queue the unlock of a locked host before other jobs, unless an unlock failed within the hour."""
	if frappe.cache.get_value(unlock_failure_key(server_name)):
		return
	frappe.enqueue(
		unlock_disk,
		queue="default",
		timeout=60,
		at_front=True,
		server_name=server_name,
		job_id=f"atlas||disk-unlock||{server_name}",
		deduplicate=True,
	)


def unlock_disk(server_name: str) -> None:
	"""Decrypt the KMS copy of a Running host's data key, and send the key to the host."""
	server = frappe.get_doc("Metal Server", server_name)
	# Atlas syncs only Running servers. A retired server never gets its key back.
	if server.status != "Running":
		return

	# The sync got disk_locked, so metald waits for the key even when its keys are loaded but not mounted.
	client = MetalClient(server)
	try:
		client.unlock_disk(decrypt_key_envelope(client.get_disk_encryption(), server_name))
	except MetalClientError, DiskUnlockError:
		frappe.cache.set_value(
			unlock_failure_key(server_name), 1, expires_in_sec=UNLOCK_FAILURE_REPEAT_SECONDS
		)
		frappe.log_error(frappe.get_traceback(), f"Could not unlock the data of Server {server_name}")


def decrypt_key_envelope(encryption: dict, server_name: str) -> bytes:
	"""Decrypt the host's KMS copy, and check that it is the copy of this server.
	A host could send the copy of a retired server, which must never get its key back."""
	key_arn = encryption.get("kms_key_arn")
	ciphertext = encryption.get("kms_ciphertext")
	if not isinstance(key_arn, str) or not key_arn.startswith("arn:") or not isinstance(ciphertext, str):
		raise DiskUnlockError("The host has no KMS copy of its data key")

	settings = frappe.get_single("Atlas Settings")
	try:
		# Never log the plaintext: it holds the key.
		plaintext = kms_decrypt(
			key_arn,
			base64.b64decode(ciphertext, validate=True),
			settings.disk_encryption_access_key_id,
			settings.get_password("disk_encryption_secret_access_key", raise_exception=False),
		)
	except (binascii.Error, BotoCoreError, ClientError) as error:
		raise DiskUnlockError(f"KMS could not decrypt the data key with {key_arn}") from error

	try:
		host = json.loads(plaintext).get("host")
	except ValueError, AttributeError:
		host = None
	if host != server_name:
		raise DiskUnlockError(f"Server {server_name} sent the KMS copy of another server")
	return plaintext


def check_kms_access(key_arn: str, public_key: str, access_key_id: str, secret_access_key: str) -> None:
	"""Encrypt a random value with the public key, and decrypt it with KMS and the access key.
	This proves that the access key has kms:Decrypt and that the public key belongs to the KMS key."""
	try:
		ciphertext = serialization.load_der_public_key(base64.b64decode(public_key, validate=True)).encrypt(
			os.urandom(32),
			padding.OAEP(mgf=padding.MGF1(hashes.SHA256()), algorithm=hashes.SHA256(), label=None),
		)
		kms_decrypt(key_arn, ciphertext, access_key_id, secret_access_key)
	except (ValueError, AttributeError, BotoCoreError, ClientError) as error:
		frappe.throw(_("KMS could not decrypt a test value with {0}: {1}").format(key_arn, error))


def kms_decrypt(key_arn: str, ciphertext: bytes, access_key_id: str, secret_access_key: str) -> bytes:
	client = boto3.client(
		"kms",
		region_name=key_arn.split(":")[3],
		aws_access_key_id=access_key_id,
		aws_secret_access_key=secret_access_key,
	)
	return client.decrypt(CiphertextBlob=ciphertext, KeyId=key_arn, EncryptionAlgorithm="RSAES_OAEP_SHA_256")[
		"Plaintext"
	]


def unlock_failure_key(server_name: str) -> str:
	return f"atlas:disk-unlock-failure:{server_name}"
