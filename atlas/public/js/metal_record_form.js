// Network actions shared by the Virtual Machine and Virtual Interface forms. hooks.py adds this file to both.
const ACTIONS = __("Actions");
const DANGEROUS = __("Dangerous Actions");
const ACTIONS_DIVIDER = "divider";

// A string action calls that method on the document. A function opens a dialog.
function addFormActions(frm, entries) {
	let has_actions = false;
	let needs_actions_divider = false;
	entries.forEach((entry) => {
		if (entry === ACTIONS_DIVIDER) {
			needs_actions_divider = has_actions;
			return;
		}

		const [label, action, condition, group, freeze_message] = entry;
		if (!condition) {
			return;
		}

		// A group can be empty in some states, so draw its divider before its first item.
		if (group === ACTIONS) {
			if (needs_actions_divider) {
				frm.page.add_divider_to_button_group(ACTIONS);
			}
			needs_actions_divider = false;
			has_actions = true;
		}

		const call = () =>
			frm
				.call({ method: action, doc: frm.doc, freeze: true, freeze_message })
				.then(() => frm.reload_doc());

		frm.add_custom_button(label, typeof action === "string" ? call : action, group);
	});
}

// Network actions that both forms show, in the same order.
function getNetworkActions(frm) {
	return [
		[__("Edit Firewall"), () => showEditFirewallDialog(frm), true, ACTIONS],
		[__("Edit Network Throughput"), () => showEditThroughputDialog(frm), true, ACTIONS],
		[
			__("Attach Public IPv4"),
			() => showAttachPublicIPDialog(frm, 4),
			!frm.doc.public_ipv4,
			ACTIONS,
		],
		[
			__("Detach Public IPv4"),
			() => detachPublicIP(frm, 4),
			Boolean(frm.doc.public_ipv4),
			ACTIONS,
		],
		[
			__("Attach Public IPv6"),
			() => showAttachPublicIPDialog(frm, 6),
			!frm.doc.public_ipv6 && !frm.doc.routed_ipv6,
			ACTIONS,
		],
		[
			__("Detach Public IPv6"),
			() => detachPublicIP(frm, 6),
			Boolean(frm.doc.public_ipv6 || frm.doc.routed_ipv6),
			ACTIONS,
		],
		[__("Edit Routes"), () => showRoutesDialog(frm), true, ACTIONS],
		[
			frm.doc.is_accessible_via_wireguard_gateway
				? __("Disable WG Gateway Access")
				: __("Enable WG Gateway Access"),
			() => setWireGuardGatewayAccess(frm),
			!frm.doc.is_network_gateway,
			ACTIONS,
		],
	];
}

function getTerminationProtectionAction(frm) {
	return [
		frm.doc.is_termination_protected
			? __("Disable Termination Protection")
			: __("Enable Termination Protection"),
		() => setTerminationProtection(frm),
		true,
		ACTIONS,
	];
}

// Only tenant 0 can hold the Atlas WG Mesh privilege.
function getNetworkDangerousActions(frm) {
	return [
		[
			frm.doc.is_privileged ? __("Revoke Privilege") : __("Grant Privilege"),
			() => showPrivilegeDialog(frm),
			frm.doc.tenant_id === 0,
			DANGEROUS,
		],
		[
			frm.doc.is_network_gateway ? __("Stop Network Gateway") : __("Make Network Gateway"),
			() => showNetworkGatewayDialog(frm),
			Boolean(frm.doc.is_privileged),
			DANGEROUS,
		],
	];
}

function terminateRecord(frm, consequence) {
	frappe.confirm(__("Terminate {0}? {1}", [frm.doc.name.bold(), consequence]), () =>
		frm
			.call({
				method: "terminate",
				doc: frm.doc,
				freeze: true,
				freeze_message: __("Requesting termination..."),
			})
			.then(() => frm.reload_doc())
	);
}

function setTerminationProtection(frm) {
	const protecting = !frm.doc.is_termination_protected;
	const message = protecting
		? __("Protect {0}? Termination and deletion are refused until you disable this.", [
				frm.doc.name.bold(),
		  ])
		: __("Unprotect {0}? Anyone with write access can then terminate it.", [
				frm.doc.name.bold(),
		  ]);

	frappe.confirm(message, () =>
		frm
			.call({
				method: "set_termination_protection",
				doc: frm.doc,
				args: { is_protected: protecting },
				freeze: true,
				freeze_message: __("Saving..."),
			})
			.then(() => frm.reload_doc())
	);
}

function showPrivilegeDialog(frm) {
	const granting = !frm.doc.is_privileged;
	const lines = granting
		? [
				__("{0} reaches every tenant, and every tenant reaches it.", [
					frm.doc.name.bold(),
				]),
				__("A privileged {0} must use tenant 0.", [__(frm.doctype)]),
		  ]
		: [
				__("{0} stops reaching other tenants, and they stop reaching it.", [
					frm.doc.name.bold(),
				]),
		  ];
	lines.push(__("Each host applies the change on its next sync. It can take up to 30 seconds."));

	frappe.confirm(lines.map((line) => `<p>${line}</p>`).join(""), () =>
		frm
			.call({
				method: "set_privileged",
				doc: frm.doc,
				args: { is_privileged: granting },
				freeze: true,
				freeze_message: granting
					? __("Granting privilege...")
					: __("Revoking privilege..."),
			})
			.then(() => {
				frappe.show_alert({
					message: __("Every host applies this within 30 seconds."),
					indicator: "orange",
				});
				frm.reload_doc();
			})
	);
}

function showEditThroughputDialog(frm) {
	frappe.prompt(
		[
			{
				fieldname: "private_network_throughput_mibps",
				fieldtype: "Int",
				label: __("Private Throughput (MiB/s)"),
				default: frm.doc.private_network_throughput_mibps,
				description: __("0 does not apply a limit."),
			},
			{
				fieldname: "public_network_throughput_mibps",
				fieldtype: "Int",
				label: __("Public Throughput (MiB/s)"),
				default: frm.doc.public_network_throughput_mibps,
				description: __("0 does not apply a limit."),
			},
		],
		(values) =>
			frm
				.call({
					method: "update_network_throughput",
					doc: frm.doc,
					args: values,
					freeze: true,
					freeze_message: __("Updating network throughput..."),
				})
				.then(() => frm.reload_doc()),
		__("Edit Network Throughput"),
		__("Save")
	);
}

function firewallRuleFields() {
	return [
		{
			fieldname: "direction",
			fieldtype: "Select",
			label: __("Direction"),
			options: "inbound\noutbound",
			reqd: 1,
			in_list_view: 1,
		},
		{
			fieldname: "protocol",
			fieldtype: "Select",
			label: __("Protocol"),
			options: "any\ntcp\nudp\nicmp",
			reqd: 1,
			in_list_view: 1,
		},
		{
			fieldname: "ports",
			fieldtype: "Data",
			label: __("Ports"),
			description: __("Use one port or one range, such as 22 or 8000-9000."),
			in_list_view: 1,
		},
		{
			fieldname: "cidrs",
			fieldtype: "Data",
			label: __("CIDRs"),
			reqd: 1,
			description: __("Separate IPv4 and IPv6 prefixes with commas or spaces."),
			in_list_view: 1,
		},
	];
}

function firewallRows(value) {
	const rows = [];
	["inbound", "outbound"].forEach((direction) => {
		(value[direction] || []).forEach((rule) => {
			rows.push({
				direction,
				protocol: rule.protocol,
				ports: rule.ports || "",
				cidrs: (rule.cidrs || []).join(", "),
			});
		});
	});
	return rows;
}

function firewallValue(enabled, rows) {
	const firewall = { enabled: Boolean(enabled), inbound: [], outbound: [] };
	(rows || []).forEach((row) => {
		if (!row.direction && !row.protocol && !row.cidrs) return;
		if (!["inbound", "outbound"].includes(row.direction)) {
			frappe.throw(__("Each firewall rule needs a direction."));
		}
		firewall[row.direction].push({
			protocol: row.protocol,
			ports: (row.ports || "").trim(),
			cidrs: (row.cidrs || "")
				.split(/[\s,]+/)
				.map((cidr) => cidr.trim())
				.filter(Boolean),
		});
	});
	return firewall;
}

function showEditFirewallDialog(frm) {
	openEditFirewallDialog(frm, JSON.parse(frm.doc.firewall_summary));
}

function openEditFirewallDialog(frm, current) {
	const dialog = new frappe.ui.Dialog({
		title: __("Edit Firewall"),
		size: "large",
		fields: [
			{
				fieldname: "blocked_ports",
				fieldtype: "Data",
				label: __("Blocked Ports"),
				default: (current.blocked_ports || []).join(", "),
				description: __(
					"Dropped for TCP and UDP in both directions, even when the firewall is disabled. Separate ports or ranges with commas or spaces."
				),
			},
			{
				fieldname: "enabled",
				fieldtype: "Check",
				label: __("Enabled"),
				default: current.enabled,
			},
			{
				fieldname: "rules",
				fieldtype: "Table",
				label: __("Allow Rules"),
				in_place_edit: true,
				data: firewallRows(current),
				fields: firewallRuleFields(),
			},
		],
		primary_action_label: __("Save"),
		primary_action({ blocked_ports, enabled, rules }) {
			const firewall = firewallValue(enabled, rules);
			firewall.blocked_ports = (blocked_ports || "").split(/[\s,]+/).filter(Boolean);
			dialog.hide();
			frm.call({
				method: "update_firewall",
				doc: frm.doc,
				args: { firewall },
				freeze: true,
				freeze_message: __("Updating firewall..."),
			}).then(() => frm.reload_doc());
		},
	});
	dialog.show();
}

function showAttachPublicIPDialog(frm, version) {
	frappe.prompt(
		{
			fieldname: "allocation",
			fieldtype: "Data",
			label: __("Allocation"),
			reqd: 1,
			default: "auto",
			description: __("Use auto or the UUID of a reserved direct allocation."),
		},
		({ allocation }) =>
			frm
				.call({
					method: "attach_public_ip",
					doc: frm.doc,
					args: { version, allocation },
					freeze: true,
					freeze_message: __("Storing public IP intent..."),
				})
				.then(() => frm.reload_doc()),
		__("Attach Public IPv{0}", [version]),
		__("Attach")
	);
}

function detachPublicIP(frm, version) {
	frappe.confirm(
		__("Detach public IPv{0} from {1}? Active connections can stop.", [
			version,
			frm.doc.name.bold(),
		]),
		() =>
			frm
				.call({
					method: "detach_public_ip",
					doc: frm.doc,
					args: { version },
					freeze: true,
					freeze_message: __("Storing public IP intent..."),
				})
				.then(() => frm.reload_doc())
	);
}

function showRoutesDialog(frm) {
	frm.call({
		method: "read_routes",
		doc: frm.doc,
		type: "GET",
		freeze: true,
		freeze_message: __("Reading routes..."),
	}).then(({ message: routes }) => {
		const dialog = new frappe.ui.Dialog({
			title: __("Routes"),
			size: "large",
			fields: [
				{
					fieldtype: "HTML",
					options: `<p class="text-muted small">${__(
						"A VM without routes reaches only the mesh. 0.0.0.0/0 via host reaches the IPv4 internet. Active connections can stop."
					)}</p>`,
				},
				{
					fieldname: "routes",
					fieldtype: "Table",
					label: __("Routes"),
					cannot_add_rows: false,
					in_place_edit: true,
					data: routes || [],
					fields: [
						{
							fieldname: "destination",
							fieldtype: "Data",
							label: __("Destination"),
							in_list_view: 1,
							reqd: 1,
							description: __("0.0.0.0/0, 2000::/3, or a range such as fdac::/16."),
						},
						{
							fieldname: "via",
							fieldtype: "Data",
							label: __("Via"),
							in_list_view: 1,
							reqd: 1,
							description: __(
								"host for the host uplink, or the WireGuard mesh IPv6 address of a gateway VM."
							),
						},
						{
							fieldname: "gateway_virtual_machine",
							fieldtype: "Link",
							options: "Virtual Machine",
							label: __("Gateway VM"),
							in_list_view: 1,
							read_only: 1,
							description: __("The known owner of this address, when available."),
						},
					],
				},
			],
			primary_action_label: __("Save"),
			primary_action(values) {
				const routes = (values.routes || []).map((route) => ({
					destination: route.destination,
					via: route.via,
				}));
				frm.call({
					method: "set_routes",
					doc: frm.doc,
					args: { routes },
					freeze: true,
				}).then(() => {
					dialog.hide();
					frm.reload_doc();
				});
			},
		});
		dialog.show();
	});
}

function showNetworkGatewayDialog(frm) {
	const message = frm.doc.is_network_gateway
		? __("Stop {0} from carrying traffic for other virtual machines?", [frm.doc.name.bold()])
		: __(
				"Let {0} carry traffic for other virtual machines? It may then send any source address.",
				[frm.doc.name.bold()]
		  );

	frappe.confirm(message, () =>
		frm
			.call({
				method: "set_network_gateway",
				doc: frm.doc,
				args: { is_network_gateway: !frm.doc.is_network_gateway },
				freeze: true,
			})
			.then(() => frm.reload_doc())
	);
}

function setWireGuardGatewayAccess(frm) {
	const is_enabled = !frm.doc.is_accessible_via_wireguard_gateway;
	const message = is_enabled
		? __("Let customer devices on this tenant's WireGuard gateways reach {0}?", [
				frm.doc.name.bold(),
		  ])
		: __("Stop WireGuard gateway access to {0}?", [frm.doc.name.bold()]);

	frappe.confirm(message, () =>
		frm
			.call({
				method: "set_wireguard_gateway_access",
				doc: frm.doc,
				args: { is_enabled },
				freeze: true,
			})
			.then(() => frm.reload_doc())
	);
}
