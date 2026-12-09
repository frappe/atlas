// Copyright (c) 2026, Frappe and contributors
// For license information, please see license.txt

frappe.ui.form.on("Atlas Instance", {
	refresh(frm) {
		if (frm.is_new() || frm.doc.status === "Archived") {
			return;
		}

		frm.add_custom_button(
			__("Configure Cluster"),
			() =>
				frappe.confirm(
					__("Install every cluster host again and apply the cluster configuration?"),
					() => frm.call({ method: "configure_cluster", doc: frm.doc })
				),
			__("Actions")
		);
		frm.add_custom_button(__("Resize Atlas VM"), () => showResizeDialog(frm), __("Actions"));
		if (frm.doc.role !== "Active") {
			frm.add_custom_button(
				__("Archive"),
				() =>
					frappe.confirm(
						__("Archive {0}? Add a new {1} instance after this.", [
							frm.doc.name,
							frm.doc.role,
						]),
						() =>
							frm
								.call({ method: "archive", doc: frm.doc })
								.then(() => frm.reload_doc())
					),
				__("Dangerous Actions")
			);
		}
	},
});

async function showResizeDialog(frm) {
	const { message: size } = await frappe.call({
		method: "atlas.atlas.doctype.atlas_instance.atlas_instance.get_atlas_vm_size",
		type: "GET",
		freeze: true,
	});
	frappe.prompt(
		[
			{
				fieldname: "vcpu_count",
				fieldtype: "Int",
				label: __("vCPUs"),
				reqd: 1,
				default: size.vcpu_count,
			},
			{
				fieldname: "memory_mib",
				fieldtype: "Int",
				label: __("Memory (MiB)"),
				reqd: 1,
				default: size.memory_mib,
				description: __(
					"A new vCPU count or memory size moves the Atlas VM to a standby. Atlas stops for a few seconds."
				),
			},
			{
				fieldname: "disk_gib",
				fieldtype: "Int",
				label: __("Disk (GiB)"),
				reqd: 1,
				default: size.disk_gib,
				description: __("The disk can only grow. It grows while the Atlas VM runs."),
			},
		],
		(values) =>
			frappe
				.call({
					method: "atlas.atlas.doctype.atlas_instance.atlas_instance.resize_atlas_vm",
					args: values,
					freeze: true,
					freeze_message: __("Checking the capacity of each host..."),
				})
				.then(() => frm.reload_doc()),
		__("Resize Atlas VM"),
		__("Resize")
	);
}
