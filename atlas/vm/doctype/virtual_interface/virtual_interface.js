/* global ACTIONS, DANGEROUS, addFormActions, getNetworkActions, getTerminationProtectionAction, getNetworkDangerousActions, terminateRecord */
frappe.ui.form.on("Virtual Interface", {
	refresh(frm) {
		if (frm.is_new()) {
			frappe.set_route("List", "Virtual Interface");
			return;
		}

		// Interface fields are edited through actions, never a direct save.
		frm.disable_save();

		addFormActions(frm, [
			...getNetworkActions(frm),
			getTerminationProtectionAction(frm),
			...getNetworkDangerousActions(frm),
			[
				__("Terminate Interface"),
				() =>
					terminateRecord(
						frm,
						__("Stop the processes that use its network namespace first.")
					),
				true,
				DANGEROUS,
			],
		]);
	},
});
