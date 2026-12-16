from __future__ import annotations

import base64
import os

import boto3
import frappe
from botocore.exceptions import BotoCoreError, ClientError
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding
from frappe import _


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
