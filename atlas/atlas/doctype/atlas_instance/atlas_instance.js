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
