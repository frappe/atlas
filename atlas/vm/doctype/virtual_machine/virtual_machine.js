/* global ACTIONS, DANGEROUS, ACTIONS_DIVIDER, addFormActions, getNetworkActions, getTerminationProtectionAction, getNetworkDangerousActions, terminateRecord */
frappe.ui.form.on("Virtual Machine", {
	refresh(frm) {
		if (frm.is_new()) {
			frappe.set_route("List", "Virtual Machine");
			return;
		}

		// VM fields are edited through actions, never a direct save.
		frm.disable_save();

		const current_state = frm.doc.current_state;
		const is_running = current_state === "running";
		const is_stopped = current_state === "stopped";
		const is_paused = current_state === "paused";
		const is_live = is_running || is_stopped || is_paused;
		const is_migrating = Boolean(frm.doc.active_migration);

		const CONSOLE = __("Console Access");
		const DIAGNOSTICS = __("Diagnostics");

		addFormActions(frm, [
			[
				__("TTY Console"),
				() => openConsole(frm, "tty"),
				is_running || is_paused || current_state === "created",
				CONSOLE,
			],
			[__("SSH Console"), () => openConsole(frm, "ssh"), is_running, CONSOLE],
			[
				__("Firecracker Log"),
				() => showDiagnostics(frm, "fetch_firecracker_log", __("Firecracker Log")),
				true,
				DIAGNOSTICS,
			],
			[
				__("VM Journal"),
				() => showDiagnostics(frm, "fetch_journal", __("VM Journal")),
				true,
				DIAGNOSTICS,
			],
			[
				__("View Migration"),
				() =>
					frappe.set_route(
						"Form",
						"Virtual Machine Migration",
						frm.doc.active_migration
					),
				is_migrating,
				ACTIONS,
			],
			ACTIONS_DIVIDER,
			[__("Start VM"), "start", is_stopped, ACTIONS, __("Starting...")],
			[__("Stop VM"), "stop", is_running || is_paused, ACTIONS, __("Stopping...")],
			[__("Reboot VM"), "reboot", is_running, ACTIONS, __("Rebooting...")],
			[__("Pause VM"), "pause", is_running, ACTIONS, __("Pausing...")],
			[__("Resume VM"), "resume", is_paused, ACTIONS, __("Resuming...")],
			ACTIONS_DIVIDER,
			[__("Snapshot VM"), () => showCreateMachineImageDialog(frm), true, ACTIONS],
			[__("Resize Disk"), () => showResizeDiskDialog(frm), true, ACTIONS],
			[__("Edit Disk Limits"), () => showEditDiskLimitsDialog(frm), true, ACTIONS],
			ACTIONS_DIVIDER,
			[__("Resize VM"), () => showResizeDialog(frm), true, ACTIONS],
			[
				__("Reset CPU Burst"),
				"reset_cpu_burst",
				Boolean(frm.doc.is_burstable),
				ACTIONS,
				__("Resetting..."),
			],
			[
				__("Edit Sleep Configuration"),
				() => showEditSleepConfigurationDialog(frm),
				true,
				ACTIONS,
			],
			ACTIONS_DIVIDER,
			[__("Edit SSH Keys"), () => showEditSSHKeysDialog(frm), true, ACTIONS],
			[__("Edit Metadata"), () => showEditMetadataDialog(frm), true, ACTIONS],
			ACTIONS_DIVIDER,
			...getNetworkActions(frm),
			ACTIONS_DIVIDER,
			[
				frm.doc.is_rescue_mode_enabled
					? __("Disable Rescue Mode")
					: __("Enable Rescue Mode"),
				() =>
					setRescueMode(
						frm,
						frm.doc.is_rescue_mode_enabled
							? "disable_rescue_mode"
							: "enable_rescue_mode"
					),
				(is_live || current_state === "failed") && !is_migrating,
				ACTIONS,
			],
			getTerminationProtectionAction(frm),
			...getNetworkDangerousActions(frm),
			[
				__("Migrate VM"),
				() => migrateVirtualMachine(frm),
				is_live && !is_migrating,
				DANGEROUS,
			],
			[
				__("Change Kernel"),
				() => showChangeKernelDialog(frm),
				frm.doc.desired_state === "running" &&
					!is_migrating &&
					!frm.doc.is_rescue_mode_enabled,
				DANGEROUS,
			],
			[
				__("Terminate VM"),
				() => terminateRecord(frm, __("The virtual machine and its data are lost.")),
				true,
				DANGEROUS,
			],
		]);
	},
});

// Diagnostics read the host over SSH and show the scrubbed output. They store no record.
function showDiagnostics(frm, method, title) {
	frm.call({ method, doc: frm.doc, freeze: true }).then(({ message }) => {
		const dialog = new frappe.ui.Dialog({
			title,
			size: "extra-large",
			fields: [{ fieldname: "output", fieldtype: "Code", read_only: 1 }],
		});
		dialog.set_value(
			"output",
			message.output || __("No output. Exit code {0}.", [message.exit_code])
		);
		dialog.show();
	});
}

function setRescueMode(frm, method) {
	frappe.confirm(
		method === "enable_rescue_mode"
			? __("Boot {0} from the rescue image at its next restart?", [frm.doc.name.bold()])
			: __("Boot {0} from its own disk at its next restart?", [frm.doc.name.bold()]),
		() =>
			frm
				.call({ method, doc: frm.doc, freeze: true, freeze_message: __("Saving...") })
				.then(() => frm.reload_doc())
	);
}

function showChangeKernelDialog(frm) {
	const dialog = new frappe.ui.Dialog({
		title: __("Change Kernel"),
		fields: [
			{
				fieldtype: "HTML",
				fieldname: "summary",
				options: __(
					'<div class="mb-3">{0} restarts now and loses its memory state.<br>Docker and eBPF need the modules for the new kernel:<br><code>apt install linux-modules-&lt;version&gt;</code></div>',
					[frm.doc.name.bold()]
				),
			},
			{
				fieldtype: "Link",
				fieldname: "kernel",
				label: __("Kernel"),
				options: "Virtual Machine Kernel",
				reqd: 1,
				get_query: () => ({ filters: { architecture: frm.doc.architecture } }),
			},
		],
		primary_action_label: __("Change and Restart"),
		primary_action({ kernel }) {
			dialog.hide();
			frm.call({
				method: "change_kernel",
				doc: frm.doc,
				args: { kernel },
				freeze: true,
				freeze_message: __("Changing kernel..."),
			}).then(() => frm.reload_doc());
		},
	});
	dialog.show();
}

function migrateVirtualMachine(frm) {
	const dialog = new frappe.ui.Dialog({
		title: __("Migrate Virtual Machine"),
		fields: [
			{
				fieldtype: "HTML",
				fieldname: "summary",
				options: __(
					"This moves {0} off {1}. It stays available until the short cutover.<br><br>Select Memory Snapshot to resume the guest on the destination.<br><br>",
					[frm.doc.name.bold(), (frm.doc.server || "").bold()]
				),
			},
			{
				fieldtype: "Link",
				fieldname: "destination_metal_server",
				label: __("Destination Metal Server"),
				options: "Metal Server",
				description: __("Leave empty to let auto select a Metal Server."),
				get_query: () => ({
					filters: {
						status: "Running",
						is_provisioning_completed: 1,
						is_externally_managed: 0,
						name: ["!=", frm.doc.server],
					},
				}),
			},
			{
				fieldtype: "Check",
				fieldname: "has_memory_snapshot",
				label: __("Memory Snapshot"),
				default: 0,
			},
			{
				fieldtype: "Check",
				fieldname: "allow_disk_only_fallback",
				label: __("Allow Disk-Only Fallback"),
				description: __("Cold boots the guest if its memory cannot move."),
				default: 1,
				depends_on: "has_memory_snapshot",
			},
		],
		primary_action_label: __("Migrate"),
		primary_action(values) {
			dialog.hide();
			frm.call({
				method: "migrate",
				doc: frm.doc,
				args: {
					destination_metal_server: values.destination_metal_server || null,
					has_memory_snapshot: Boolean(values.has_memory_snapshot),
					allow_disk_only_fallback: Boolean(values.allow_disk_only_fallback),
				},
				freeze: true,
				freeze_message: __("Scheduling migration..."),
			}).then((response) => {
				if (response.message) {
					frappe.set_route("Form", "Virtual Machine Migration", response.message);
				} else {
					frm.reload_doc();
				}
			});
		},
	});
	dialog.show();
}

function openConsole(frm, mode) {
	// Open a tab before the async token request to avoid popup blocking.
	const consoleTab = window.open("about:blank", "_blank");
	frm.call({
		method: "get_console_token",
		doc: frm.doc,
		args: { mode },
		freeze: true,
		freeze_message: __("Opening console..."),
	}).then((response) => {
		const token = response.message && response.message.token;
		if (!token) {
			if (consoleTab) consoleTab.close();
			frappe.msgprint(__("Could not open the console."));
			return;
		}
		// Keep the token in the fragment.
		const url =
			response.message.console_url || "/vm_console#token=" + encodeURIComponent(token);
		if (consoleTab) {
			// The public console must not reach this Desk tab.
			consoleTab.opener = null;
			consoleTab.location = url;
		} else {
			window.open(url, "_blank");
		}
	});
}

function showCreateMachineImageDialog(frm) {
	frappe.prompt(
		[
			{ fieldname: "title", fieldtype: "Data", label: __("Image Title"), reqd: 1 },
			{ fieldname: "cache_image", fieldtype: "Check", label: __("Cache Image") },
			{
				fieldname: "memory_snapshot",
				fieldtype: "Check",
				label: __("Memory Snapshot"),
				description: __("Uses this VM's current CPU, memory, and disk."),
			},
			{
				fieldname: "is_termination_protected",
				fieldtype: "Check",
				label: __("Termination Protection"),
				description: __("The image cannot be deleted until this is disabled."),
			},
		],
		(values) =>
			frm
				.call({
					method: "create_machine_image",
					doc: frm.doc,
					args: values,
					freeze: true,
					freeze_message: __("Creating image record..."),
				})
				.then((response) =>
					frappe.set_route("Form", "Virtual Machine Image", response.message)
				),
		__("Create Machine Image"),
		__("Create")
	);
}

function showResizeDiskDialog(frm) {
	frappe.prompt(
		{
			fieldname: "disk_mib",
			fieldtype: "Int",
			label: __("New Disk Size (MiB)"),
			reqd: 1,
			default: frm.doc.disk_mib,
			description: __("The disk can only grow. Current size is {0} MiB.", [
				frm.doc.disk_mib,
			]),
		},
		({ disk_mib }) =>
			frm
				.call({
					method: "resize_disk",
					doc: frm.doc,
					args: { disk_mib },
					freeze: true,
					freeze_message: __("Resizing disk..."),
				})
				.then(() => frm.reload_doc()),
		__("Resize Disk"),
		__("Resize")
	);
}

function showEditSSHKeysDialog(frm) {
	const dialog = new frappe.ui.Dialog({
		title: __("Edit SSH Keys"),
		size: "large",
		fields: [
			{
				fieldname: "ssh_keys",
				fieldtype: "Small Text",
				label: __("SSH Keys"),
				default: frm.doc.ssh_keys,
				description: __("One public key per line."),
			},
		],
		primary_action_label: __("Save"),
		primary_action({ ssh_keys }) {
			dialog.hide();
			frm.call({
				method: "replace_ssh_keys",
				doc: frm.doc,
				args: {
					ssh_keys: (ssh_keys || "")
						.split("\n")
						.map((line) => line.trim())
						.filter((line) => line),
				},
				freeze: true,
				freeze_message: __("Updating SSH keys..."),
			}).then(() => frm.reload_doc());
		},
	});
	dialog.show();
}

function showEditMetadataDialog(frm) {
	const dialog = new frappe.ui.Dialog({
		title: __("Edit Metadata"),
		fields: [
			{
				fieldname: "metadata",
				fieldtype: "Code",
				options: "JSON",
				label: __("Metadata"),
				default: frm.doc.metadata || "{}",
				description: __("A JSON object of string keys and values."),
			},
		],
		primary_action_label: __("Save"),
		primary_action({ metadata }) {
			let parsed;
			try {
				parsed = JSON.parse(metadata || "{}");
			} catch (error) {
				frappe.msgprint(__("Metadata must be valid JSON."));
				return;
			}
			dialog.hide();
			frm.call({
				method: "replace_metadata",
				doc: frm.doc,
				args: { metadata: parsed },
				freeze: true,
				freeze_message: __("Updating metadata..."),
			}).then(() => frm.reload_doc());
		},
	});
	dialog.show();
}

function showResizeDialog(frm) {
	frappe.prompt(
		[
			{
				fieldname: "cpu_millicores",
				fieldtype: "Int",
				label: __("CPU (millicores)"),
				reqd: 1,
				min: 100,
				max: 32000,
				default: frm.doc.cpu_millicores,
				description: __(
					"The valid range is 100 to 32000 millicores. 1000 millicores equals one CPU core."
				),
				show_description_on_click: 1,
			},
			{
				fieldname: "memory_mib",
				fieldtype: "Int",
				label: __("Memory (MiB)"),
				reqd: 1,
				default: frm.doc.memory_mib,
			},
			{
				fieldname: "disk_mib",
				fieldtype: "Int",
				label: __("Disk (MiB)"),
				reqd: 1,
				default: frm.doc.disk_mib,
				description: __("The disk can only grow."),
			},
			{ fieldtype: "Section Break", label: __("CPU Burst") },
			{
				fieldname: "is_burstable",
				fieldtype: "Check",
				label: __("Burstable"),
				default: frm.doc.is_burstable,
			},
			{
				fieldname: "baseline_cpu_millicores",
				fieldtype: "Int",
				label: __("Baseline CPU (millicores)"),
				default: frm.doc.baseline_cpu_millicores,
				depends_on: "is_burstable",
				description: __(
					"The CPU the VM can always use. Must not exceed CPU. 0 uses 20% of CPU."
				),
			},
			{
				fieldname: "sliding_window_minutes",
				fieldtype: "Int",
				label: __("Sliding Window (Minutes)"),
				default: frm.doc.sliding_window_minutes,
				depends_on: "is_burstable",
				description: __("How far back average CPU use is measured. 1 to 1440. 0 uses 60."),
			},
		],
		(values) =>
			frm
				.call({
					method: "resize",
					doc: frm.doc,
					args: getChangedValues(frm, values),
					freeze: true,
					freeze_message: __("Resizing..."),
				})
				.then((response) => {
					if (response.message) {
						frappe.show_alert({
							message: __("The host has no room. Moving the VM to another host."),
							indicator: "blue",
						});
					}
					frm.reload_doc();
				}),
		__("Resize VM"),
		__("Resize")
	);
}

function showEditSleepConfigurationDialog(frm) {
	frappe.prompt(
		[
			{
				fieldname: "sleep_after_idle_seconds",
				fieldtype: "Int",
				label: __("Sleep After Idle (Seconds)"),
				default: frm.doc.sleep_after_idle_seconds,
				description: __("0 disables automatic idle sleep."),
			},
			{
				fieldname: "deep_sleep_after_idle_seconds",
				fieldtype: "Int",
				label: __("Deep Sleep After Idle (Seconds)"),
				default: frm.doc.deep_sleep_after_idle_seconds,
				description: __("0 disables deep sleep."),
			},
			{
				fieldname: "coma_after_idle_seconds",
				fieldtype: "Int",
				label: __("Coma After Idle (Seconds)"),
				default: frm.doc.coma_after_idle_seconds,
				description: __("Must exceed Deep Sleep After Idle. 0 disables coma."),
			},
		],
		(values) =>
			frm
				.call({
					method: "resize",
					doc: frm.doc,
					args: getChangedValues(frm, values),
					freeze: true,
					freeze_message: __("Saving..."),
				})
				.then(() => frm.reload_doc()),
		__("Edit Sleep Configuration"),
		__("Save")
	);
}

function getChangedValues(frm, values) {
	return Object.fromEntries(
		Object.entries(values).filter(([field, value]) => value !== frm.doc[field])
	);
}

function showEditDiskLimitsDialog(frm) {
	frappe.prompt(
		[
			{
				fieldname: "disk_throughput_mibps",
				fieldtype: "Int",
				label: __("Disk Throughput (MiB/s)"),
				default: frm.doc.disk_throughput_mibps,
				description: __("Covers reads and writes. 0 does not apply a limit."),
			},
			{
				fieldname: "disk_iops",
				fieldtype: "Int",
				label: __("Disk IOPS"),
				default: frm.doc.disk_iops,
				description: __("Covers reads and writes. 0 does not apply a limit."),
			},
		],
		(values) =>
			frm
				.call({
					method: "update_disk_limits",
					doc: frm.doc,
					args: values,
					freeze: true,
					freeze_message: __("Updating disk limits..."),
				})
				.then(() => frm.reload_doc()),
		__("Edit Disk Limits"),
		__("Save")
	);
}
