# Possible intrusion on a host

Someone changed access to a host, or its security agents stopped. The alert key tells which:

- `file_changed:root_ssh`, `file_changed:identity`, `file_changed:scope`, `file_changed:sshd_config` (High): someone changed the SSH keys of root, the accounts, sudo or the SSH server.
- `file_changed:systemd_units`, `file_changed:cron` (Medium): a new or changed service or timed job. An upgrade of metald also does this.
- `temporary_program:` (High): a program ran from `/tmp`, `/var/tmp`, `/dev/shm` or memory.
- `sign-in:` (High): an SSH key or address that opened no host in the last 30 days.
- `failed-sign-in:` (Medium): 20 or more failed SSH sign-ins from one address in 15 minutes.
- `stopped:`, `audit_disabled:` (High): auditd, the Wazuh agent or the Datum agent does not run. The other alerts of this rule can miss events.

The user `unset` is a service or a console of the host, not an SSH session.

1. Look for work that explains it: an SSH task or a Metal Server Console run in Atlas at that time. Ask the person who ran it, or who worked on the host, by chat or a call.
2. If nothing explains it, do not restart the host and do not delete files. They are evidence. Remove the key or account that let them in, and end its sessions with `loginctl terminate-session`.
3. Read what they did: `ausearch -i -k root_commands -ts <time>` on the host. If the audit log is gone, use the copy in Wazuh.
4. For `stopped:`, read `journalctl -u <unit>`. Start the unit again after you know who or what stopped it.
5. If someone was on the host, change each secret on it: the metald token, the Datum token and the SSH key of Atlas. Then look for the same key and address on the other hosts.
