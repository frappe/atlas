# Atlas access changed

Someone changed access to Atlas or tries to get in, or Atlas stopped to send its security events. The alert key tells which:

- `script:` (High): a new or changed Server Script. It can run code in Atlas.
- `ssh-keys:` (High): someone changed the SSH keys of the bench user on the Atlas server. That user can enter every host. Atlas cannot read the keys of root, so a change there raises no alert.
- `events-stopped` (High): Datum got no security events for 15 minutes. The other alerts of this rule cannot fire.
- `access:` (Medium): a new user, or a user with changed roles.
- `console:` (Medium): a person ran Python in the System Console.
- `secret:` (Medium): someone read a password or made an API key.
- `network:` (Medium): someone opened Desk or signed in from a network that is new in the last 30 days. It can be a new home or mobile connection.
- `sign-in:` (Medium): 20 or more failed sign-ins from one address in 15 minutes.

1. Ask the user in the alert if they did it. Use chat or a call, not email. A `network:` or `secret:` alert has no user, so ask the team who uses that address.
2. If they did not, disable the user and end their sessions in Atlas Desk. Then disable the script, or remove the new user or role.
3. For `sign-in:`, look for a `request_login` event from the same address in the Atlas Logs. If there is one, find the user in the Activity Log and do step 2.
4. For `ssh-keys:`, compare each key in the file with the keys of the team. Remove a key that nobody knows, end its SSH sessions, and change the SSH key that Atlas uses for its hosts.
5. After step 2, change each secret that the user could read. Then look at their SSH tasks and record changes in the Atlas Logs (source `event`).
6. For `events-stopped`, read the Error Log and the Scheduled Job Log for `publish_security_events`. If someone turned the job off, turn it on and do step 2 for that user. After the job works again, read the events of the gap in the Atlas Logs, because an event older than 1 hour does not alert.
