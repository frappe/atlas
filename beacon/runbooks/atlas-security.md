# Atlas access changed

Someone changed access to Atlas, or tries to get in. The alert key tells which:

- `script:` (High): a new or changed Server Script. It can run code in Atlas.
- `access:` (Medium): a new user, or a user with changed roles.
- `console:` (Medium): a person used the System Console.
- `sign-in:` (Medium): 20 or more failed sign-ins from one address in 15 minutes.

1. Ask the user in the alert if they made the change. Use chat or a call, not email.
2. If they did not, disable the user and end their sessions in Atlas Desk. Then disable the script, or remove the new user or role.
3. For `sign-in:`, look for a `request_login` event from the same address in the Atlas Logs. If there is one, find the user in the Activity Log and do step 2.
4. After step 2, change each secret that the user could read. Then look at their SSH tasks and record changes in the Atlas Logs (source `event`).
