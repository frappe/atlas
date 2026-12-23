# Disk encryption

Metal encrypts the VM data of a new host with ZFS native encryption. When a disk leaves the server, its VM disks, images and VM records cannot be read without the key. The key never leaves the host in plain form, except when Atlas sends it back to a locked host.

## What is encrypted

Host setup encrypts the data datasets of each new host with the KMS key in Atlas Settings. Each data dataset is an encryption root, and all of them use one random 32-byte key.

| Dataset | Encrypted | Holds |
| --- | --- | --- |
| `<pool>/images`, `<pool>/vms`, `<pool>/staging`, `<pool>/warm` | Yes | Images, VM disks, upload staging and warm disks. |
| `<pool>/data` at `/var/lib/metal/data` | Yes | VM records, kernels, image files, warm boot memory and staged snapshots. `machines`, `kernels`, `images` and `snapshots` in `/var/lib/metal` are symbolic links into it. metald hard-links kernels and memory files into each VM jail, and a hard link cannot cross file systems. |
| `<pool>/state` at `/var/lib/metal` | No | metald configuration and TLS files. metald always starts from it. |

A host set up before disk encryption keeps unencrypted datasets and its VM records on `<pool>/state`.

A VM disk is a clone of an image, and a ZFS clone always uses the key of its source. A VM that migrates to an unencrypted host is stored unencrypted there. Sleep snapshots and Machine images go to object storage decrypted.

## Where the key is stored

The pool root keeps two copies of the key as ZFS user properties. ZFS can read them while the data is locked.

| Property | Content |
| --- | --- |
| `org.frappe.metal:kms-ciphertext` | The key envelope, encrypted with the public key of the Atlas KMS key. Only KMS can decrypt it. |
| `org.frappe.metal:kms-key-arn` | The KMS key that encrypted the envelope. |
| `org.frappe.metal:tpm-credential` | The key sealed to the host TPM 2.0 by `systemd-creds`, with no PCR binding. Only a host with a TPM has it. |

The envelope is JSON with `version`, `host` (the Metal Server name), `pool_guid` and the Base64 `key`. Setup encrypts it with RSAES-OAEP SHA-256, so the host makes no AWS call.

## How a host unlocks at boot

ZFS mounts `<pool>/state` at boot and leaves the encrypted datasets locked. metald checks the key status once, before it starts anything else.

1. **The keys are loaded.** metald restarted without a reboot. It mounts any dataset that is not mounted, then starts as usual.
2. **The host has a TPM.** metald unseals the TPM copy, loads the key into each encryption root, mounts the datasets and starts as usual.
3. **The host has no TPM, or the unseal fails.** metald starts in locked mode and waits for Atlas.

In locked mode, metald serves only the health check, `/v1/versions` and the disk encryption routes. It answers every other route, including `/v1/sync`, with HTTP 503 and the error code `disk_locked`. It starts no VM, migration, image import or upload.

## How Atlas unlocks a host

1. The sync gets `disk_locked`. Atlas stores no capacity sample, so placement skips the host within 2 minutes.
2. Atlas queues one unlock job at the front of the queue.
3. The job continues only for a `Running` server. A `Stopped` or `Deleted` server never gets its key.
4. The job decrypts the KMS copy. It sends the envelope to metald only when the envelope names this server. A host that sends the copy of another server, such as a retired one, gets nothing.
5. metald checks the envelope version, the pool GUID and the key size, then loads the key. A host with a TPM seals the key to its current TPM, so its next boot needs no KMS. A failed seal is only logged.
6. metald exits with code 1, so systemd starts it again after 5 seconds, also with an older unit that has `Restart=on-failure`. The new start finds the keys loaded and starts the VMs.

A host with no TPM takes this path after each boot. A host with a TPM takes it only when the TPM fails or the disks move to another server.

## Configuration

The 4 fields in **Atlas Settings > Storage > Disk Encryption** are mandatory. Host setup refuses a new host without the KMS key. An Atlas setup file gives them in the `[atlas.disk_encryption]` table.

| Field | Value |
| --- | --- |
| KMS Key ARN | An asymmetric KMS key with key spec `RSA_4096` and key usage `ENCRYPT_DECRYPT`. |
| KMS Public Key | The Base64 DER public key, for example from `aws kms get-public-key --key-id <arn> --query PublicKey --output text`. |
| Access Key ID, Secret Access Key | IAM credentials that can call only `kms:Decrypt` on that key. |

The KMS Key ARN and the KMS Public Key are read-only after the first save. The access key can change. When one of the 4 values changes, the save encrypts a random value with the public key. Then it asks KMS to decrypt the value with the access key. A wrong access key, or a public key of another KMS key, stops the save.

Example IAM policy:

```json
{
  "Version": "2012-10-17",
  "Statement": [{ "Effect": "Allow", "Action": "kms:Decrypt", "Resource": "<kms-key-arn>" }]
}
```

Never delete or disable the KMS key while a host uses it. A host with no TPM cannot start its VMs without it.

## Failure and recovery

| Failure | Result |
| --- | --- |
| The TPM unseal fails | metald starts locked and Atlas unlocks it through KMS. |
| `libtss2-rc0t64` is missing on a host with a TPM | systemd cannot use the TPM. metald logs a warning, reports `has_tpm: false` and unlocks through KMS. Install the package, then restart metald. |
| KMS Decrypt or the unlock call fails | Atlas logs the error once and tries again after one hour. The host stays out of placement. |
| The envelope names another server | Atlas logs the error and sends nothing. |
| The envelope is for another pool | metald answers 422 `invalid_envelope` and stays locked. |
| Atlas is down | A locked host stays locked until Atlas is back. |
| Setup stops after it created some data datasets | Setup refuses to continue, because the key of the first run is lost. Destroy the empty data datasets, then run setup again. |

Check the state of a host with `zfs get -r keystatus <pool>` and `journalctl -u metal`. Atlas logs a failed unlock as "Could not unlock the data of Server ...".

::: details Source code and tests

- [Host setup](../../atlas/scripts/install-metal-storage.sh) creates the key, the copies and the encrypted datasets.
- [Encryption package](../../metal/internal/storage/encryption/keystore.go) reads the key status, unseals the TPM copy and checks the envelope. [Keystore tests](../../metal/internal/storage/encryption/keystore_test.go) check each path.
- [Locked start](../../metal/cmd/metald/disk_encryption.go) and the [disk encryption API](../../metal/internal/api/disk_encryption.go) serve a locked host. [API tests](../../metal/internal/api/disk_encryption_test.go) check the 503 and the unlock.
- [Atlas unlock job](../../atlas/metal_server/core/disk_unlock.py) calls KMS. [Unlock tests](../../atlas/metal_server/core/test_disk_unlock.py) check the retired-server rules and the retry delay.

:::
