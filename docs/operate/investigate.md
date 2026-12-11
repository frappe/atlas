# Investigate a problem with an agent

Atlas runs two [Flow](https://github.com/frappe/frappe/tree/develop/frappe/flow) agents that investigate a regional problem. They read telemetry, records, and hosts with fixed tools. Every tool result is scrubbed, so the model never receives a credential.

| Agent | Who starts it | Can change state |
| --- | --- | --- |
| `atlas/Atlas Investigator` | Central, through `POST /api/atlas/investigations` | No. It has only read-only tools. |
| `atlas/Atlas Engineer Assistant` | An Atlas engineer, in the Flow chat (`/flow`) | Yes, after the engineer approves each call in the chat. |

No agent can terminate a VM, archive a host, delete a record, or read a password or a console token.

## Configuration

Do these steps once for each region, in this order:

1. In the Desk, create a **Flow Provider**. Set **Provider** to the LiteLLM provider name, such as `openrouter`, and set its **API Key**. Set **Base URL** only for an OpenAI-compatible endpoint that you host.
2. Create a **Flow Model** for the agents. Select the provider, and set **Model ID** to the provider name and the model, such as `openrouter/deepseek/deepseek-v4.1-flash-1017`.
3. Create a second Flow Model for embeddings, such as `openrouter/openai/text-embedding-3-small`. Select it as **Embedding Model** in **Flow Knowledge Settings**.
4. Create a read-only ClickHouse user on the regional Datum database, with `readonly = 2 CONST` and only `SELECT`:

   ```sql
   CREATE USER atlas_investigator IDENTIFIED WITH sha256_password BY '<password>'
     SETTINGS readonly = 2 CONST, max_execution_time = 30 MAX 60;
   GRANT SELECT ON datum.* TO atlas_investigator;
   ```

5. In **Atlas Settings > LLM Investigation**, set these fields:

   | Field | Value |
   | --- | --- |
   | Investigation Model | The Flow Model from step 2. Without it, Atlas does not create the agents. |
   | Enable Investigation | Turn it on. It is off by default, and while it is off, Atlas refuses `POST /api/atlas/investigations` and every agent tool call. |
   | ClickHouse URL, Database, Username, Password | The ClickHouse HTTP URL, such as `http://127.0.0.1:8123`, the `datum` database, and the user from step 4. |

6. Run `pilot --site SITE migrate`. It creates the two agents and their skills, and loads the Atlas documents into the knowledge base. The knowledge base needs the embedding model of Flow Knowledge Settings. Without it, the agents have no knowledge base. If the load fails, the migrate prints the error and continues. To load the documents without a migrate, run `pilot --site SITE execute atlas.operations.investigator.knowledge.load_knowledge_base`.

## How an investigation works

1. The agent loads the `incident-investigation` skill.
2. It checks the telemetry age of each resource.
3. It finds what changed on each affected host, then tests 2 to 4 possible causes against Datum.
4. It reads a host over SSH only for data that Datum does not have: the Firecracker log, journal lines below warning, live state, or a host with stale telemetry.
5. It writes a report: the cause, impact, confidence, an ASCII cause chain, a table for each group of resources and for the timeline, evidence, ruled-out causes, unexplained observations, and next steps.

Every reply uses ASD-STE100 Simplified Technical English as a short bullet list. The `simplified-technical-english` skill has the rules. An engineer can start either skill from the **Skills** menu or with `/skill:<name>` in the Flow chat.

A Central investigation that reaches the iteration limit gets one more turn to write its report from the evidence it has.

## Tools

| Group | Tools | Approval |
| --- | --- | --- |
| Telemetry | `get_telemetry_freshness`, `list_saved_queries`, `run_saved_query`, `query_telemetry`, `get_counter_increase`, `get_reconciler_status` | None |
| Records | `find_resources`, `describe_host`, `describe_virtual_machine`, `list_recent_errors`, `read_error_log`, `get_host_changes`, `wait` | None |
| Host reads | `read_firecracker_log`, `read_virtual_machine_journal`, `read_metald_journal`, `check_host_health`, `run_read_only_command`, `read_redfish_resource` | None |
| Desk actions (engineer only) | `list_desk_actions`, `run_desk_action` | None |
| BMC (engineer only) | `run_redfish_request`, `run_ipmitool` | None. The agent asks the engineer before a change. |
| Changes (engineer only) | `run_dangerous_desk_action`, `set_record_value`, `run_command` | Each call |
| Records (engineer only) | `save_investigation` | None |

An agent can run only the Desk actions in `ALLOWED_ACTIONS` in `atlas/operations/investigator/desk_actions.py`. Every other method is blocked, such as terminate, archive, deletion, and methods that return a secret.

- A normal action is the method behind an **Actions** or **Diagnostics** button. `run_desk_action` runs it without approval, except on a VM of a customer tenant.
- A dangerous action is a **Dangerous Actions** button or a fleet change, such as Upgrade Metald or a Metald Update rollout. `run_dangerous_desk_action` runs it after approval.

Update `ALLOWED_ACTIONS` when you add a button or move it between groups.

`set_record_value` changes one editable field, such as **In Maintenance** of a Metal Server, and saves the record as the form does.

`run_read_only_command` accepts a command only when each program, subcommand and option is on the allow-list in `atlas/operations/investigator/command_policy.py`. It refuses any character outside letters, digits, spaces, quotes and `- _ . / , : = @ + % ^ | ; &`, so comments, newlines, globs, redirection and substitution cannot change what bash runs. It also refuses state-changing subcommands such as `systemctl restart` or `ip link set`, output that holds a key such as `wg show all dump`, and paths that can hold a secret. Programs that read file content, such as `cat`, `grep` and `tail`, can read only `/var/log`, `/proc`, a few `/sys` folders and a few `/etc` files, so a device or a key file is never opened.

No tool connects to a VM of a customer tenant, because Atlas has no SSH key on it.

A read tool runs over SSH and returns the scrubbed output directly. Its record is the row in the Investigation log. A `run_command` call on a host is a Metal Server Console Log with **Scrub Output** on, and on a tenant 0 VM it is an SSH Task.

## Investigation records

An **Investigation** stores the problem, the context, the outcome, and an audit log. Each chat with an Atlas agent has exactly one Investigation:

- Central creates one with `POST /api/atlas/investigations` and reads it with `GET /api/atlas/investigations/{id}`. Atlas fills the outcome when the run ends.
- An engineer chat gets one at its first tool call. Its problem is the first message, and its title is the title of the chat. The agent calls `save_investigation` to write the problem, the outcome, and the decisions. A second call updates the same record.

The status follows the latest run of the chat. A running run, or a run that waits for approval, is Running. A completed run is Completed, and a failed run is Failed. A new message in the chat makes the Investigation Running again. Atlas marks a queued or running Investigation as Failed when it and its chat have no activity for 3 hours.

Atlas writes one log row for each tool call, when the tool runs. The model cannot change these rows, and nobody can edit them in the Desk. A row has:

| Field | Value |
| --- | --- |
| Kind | Tool Call for a read, Action for a Desk action, a command, or a field change, Decision from `save_investigation` |
| Status | Success, Failed, or Refused. A refused or failed call is logged too. |
| User, Approved | The chat owner. Approved is set when the person in the chat approved the call. It is not set when the chat skips approval. |
| Reference | The console log or SSH Task of the call, else the record that a Desk action acted on |
| Detail | The scrubbed arguments, and the scrubbed result or error |

The reference is text, not a Link field, so that you can still delete an old console log or SSH Task. The form shows it as a link. A denied approval runs no tool, so it has no row.
