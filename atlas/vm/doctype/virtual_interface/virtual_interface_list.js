function showCreateVirtualInterfaceDialog() {
	const dialog = new frappe.ui.Dialog({
		title: __("Create Virtual Interface"),
		fields: [
			{
				fieldname: "tenant_id",
				fieldtype: "Int",
				label: __("Tenant ID"),
				default: 0,
			},
			{
				fieldname: "server",
				fieldtype: "Link",
				label: __("Server"),
				options: "Metal Server",
				reqd: 1,
				get_query: () => ({ filters: { status: "Running" } }),
			},
			{
				fieldname: "is_privileged",
				fieldtype: "Check",
				label: __("Is Privileged"),
				depends_on: "eval: doc.tenant_id === 0",
			},
			{
				fieldname: "is_termination_protected",
				fieldtype: "Check",
				label: __("Is Termination Protected"),
			},
		],
		primary_action_label: __("Create"),
		primary_action(values) {
			frappe.call({
				method: "atlas.vm.doctype.virtual_interface.virtual_interface.create",
				args: { ...values, tenant_id: values.tenant_id || 0 },
				freeze: true,
				freeze_message: __("Sending Virtual Interface request"),
				callback(response) {
					dialog.hide();
					if (response.message.is_draft) {
						frappe.show_alert({
							message: __(
								"Metal did not confirm the request. Atlas kept the draft."
							),
							indicator: "orange",
						});
					}
					frappe.set_route("Form", "Virtual Interface", response.message.name);
				},
			});
		},
	});
	dialog.show();
}

frappe.listview_settings["Virtual Interface"] = {
	add_fields: ["is_draft", "is_terminating", "current_state", "desired_state"],
	get_indicator(doc) {
		if (doc.is_draft) return [__("Draft"), "orange", "is_draft,=,1"];
		if (doc.is_terminating) return [__("Terminating"), "red", "is_terminating,=,1"];
		const state = doc.current_state || "unknown";
		const color = state === doc.desired_state ? "green" : "orange";
		return [__(state), color, `current_state,=,${state}`];
	},
	refresh(listview) {
		listview.page.clear_primary_action();
		if (!has_common(frappe.user_roles, ["System Manager"])) return;
		listview.page.set_primary_action(
			__("Create Virtual Interface"),
			showCreateVirtualInterfaceDialog
		);
	},
};
