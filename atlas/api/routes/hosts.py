from __future__ import annotations

from typing import TYPE_CHECKING, Any

import frappe
from frappe import _

from atlas.api.core.base import (
	ApiResult,
	ListQuery,
	Page,
	add_tag_filter,
	build_page,
	get_owned_document,
)
from atlas.api.core.docs import api_docs
from atlas.api.core.errors import ApiError
from atlas.api.models import (
	HostAccessGrantPayload,
	HostAccessResponse,
	HostAccessRevokePayload,
	HostDetailResponse,
	HostPowerPayload,
	HostResponse,
	HostTagsPayload,
)
from atlas.api.router import hosts
from atlas.atlas.core.server_providers.base import ProviderOperationError, ServerPowerAction
from atlas.atlas.core.tags import read_tags_for
from atlas.auth.identity import get_current_tenant_id, require_tenant_zero_operator
from atlas.service.core.warpgate.access import HostAccess

if TYPE_CHECKING:
	from atlas.metal_server.doctype.metal_server.metal_server import MetalServer

POWER_RESPONSES = {
	202: {"description": "The host accepted the action. Poll the host route."},
	404: {"description": "The host does not exist, or the tenant does not manage it."},
	409: {"description": "Atlas still sets up the host."},
	503: {"description": "The host did not accept the action. `error.code` is `power_action_failed`."},
}


def request_host_power_action(host_id: str, action: ServerPowerAction) -> ApiResult[HostResponse]:
	"""Send one power action to a host that the request tenant manages."""
	server: MetalServer = get_owned_document("Metal Server", host_id)
	try:
		server.run_power_action(action)
	except ProviderOperationError as error:
		# The provider error can name the BMC address, so only the Error Log gets it.
		frappe.log_error(
			f"Power action {action} failed",
			reference_doctype="Metal Server",
			reference_name=server.name,
			defer_insert=True,
		)
		raise ApiError(
			"The host did not accept the power action.", code="power_action_failed", status=503
		) from error

	server.add_comment(
		"Info", _("Tenant {0} requested the {1} power action.").format(get_current_tenant_id(), action)
	)
	return ApiResult(HostResponse.from_document(server), status=202)


@hosts.get("")
@api_docs()
def list_hosts(query: ListQuery) -> Page[HostResponse]:
	"""List hosts.

	Returns the Metal hosts that the tenant manages, with their tags, in title order. Tenant 0 gets every host that is not deleted. Pass `tag` to narrow them.
	"""
	tenant_id = get_current_tenant_id()
	filters: dict[str, Any] = {"status": ["!=", "Deleted"]}
	if tenant_id != 0:
		filters |= {"is_externally_managed": 1, "managed_by_tenant_id": tenant_id}
	if not add_tag_filter("Metal Server", query, filters):
		return build_page([], query)
	rows = frappe.get_all(
		"Metal Server",
		filters=filters,
		fields=["name", "title", "status"],
		order_by="title asc",
		offset=query.offset,
		limit=query.fetch_limit,
	)
	tags = read_tags_for("Metal Server", [row.name for row in rows])
	return build_page(
		[
			HostResponse(id=row.name, title=row.title, status=row.status.lower(), tags=tags[row.name])
			for row in rows
		],
		query,
	)


@hosts.get("<host_id>")
@api_docs()
def get_host(host_id: str) -> HostDetailResponse:
	"""Get a host.

	Returns one host that the tenant manages, with its live power state.
	"""
	return HostDetailResponse.from_document(get_owned_document("Metal Server", host_id))


@hosts.patch("<host_id>/tags")
@api_docs(
	request_example={"role": "postgres", "old-label": None},
	responses={400: {"description": "A tag breaks a limit, or the request names no tag."}},
)
def change_host_tags(host_id: str, payload: HostTagsPayload) -> HostResponse:
	"""Change host tags.

	A value adds or changes a tag, and `null` removes it. Tags that the request does not name stay.
	"""
	server: MetalServer = get_owned_document("Metal Server", host_id, for_update=True)
	server.change_tags(payload.root)
	return HostResponse.from_document(server)


@hosts.post("<host_id>/actions/power-on")
@api_docs(responses=POWER_RESPONSES)
def power_on_host(host_id: str) -> ApiResult[HostResponse]:
	"""Power on a host.

	Poll the host route until `power_state` is `On`.
	"""
	return request_host_power_action(host_id, ServerPowerAction.START)


@hosts.post("<host_id>/actions/power-off")
@api_docs(request_example={"force": False}, responses=POWER_RESPONSES)
def power_off_host(host_id: str, payload: HostPowerPayload) -> ApiResult[HostResponse]:
	"""Power off a host.

	Asks the operating system to shut down. With `force`, the host loses power at once. Poll the host route until `power_state` is `Off`.
	"""
	action = ServerPowerAction.FORCE_STOP if payload.force else ServerPowerAction.STOP
	return request_host_power_action(host_id, action)


@hosts.post("<host_id>/actions/reboot")
@api_docs(request_example={"force": False}, responses=POWER_RESPONSES)
def reboot_host(host_id: str, payload: HostPowerPayload) -> ApiResult[HostResponse]:
	"""Reboot a host.

	Asks the operating system to restart. With `force`, the host resets at once. `power_state` can stay `On` during a reboot.
	"""
	action = ServerPowerAction.FORCE_REBOOT if payload.force else ServerPowerAction.REBOOT
	return request_host_power_action(host_id, action)


@hosts.post("<host_id>/access/grant")
@api_docs(
	request_example={"email": "alice@frappe.io", "expires_at": "2026-10-02T14:00:00Z"},
	responses={
		200: {
			"description": "The person can open the host until expires_at. A repeated grant moves the end time."
		},
		404: {"description": "The host does not exist."},
		503: {"description": "This region has no Warpgate, or it did not answer. Retry later."},
	},
)
def grant_host_access(host_id: str, payload: HostAccessGrantPayload) -> HostAccessResponse:
	"""Grant host access.

	Opens one host, or every host when the ID is `all`, to one person until `expires_at`. Atlas registers the person in Warpgate when needed, so they can sign in with Central afterwards.
	"""
	require_tenant_zero_operator()
	email = HostAccess(host_id).grant(payload.email, payload.expires_at)
	return HostAccessResponse(host_id=host_id, email=email, expires_at=payload.expires_at)


@hosts.post("<host_id>/access/revoke")
@api_docs(
	request_example={"email": "alice@frappe.io"},
	responses={
		204: {
			"description": "The person can no longer open the host, and has no live session to it. Revoking twice is safe."
		},
		404: {"description": "The host does not exist."},
		503: {"description": "This region has no Warpgate, or it did not answer. Retry later."},
	},
)
def revoke_host_access(host_id: str, payload: HostAccessRevokePayload) -> ApiResult[None]:
	"""Revoke host access.

	Closes one host, or every host when the ID is `all`, to one person now, and ends the person's live sessions to the hosts they can no longer open.
	"""
	require_tenant_zero_operator()
	HostAccess(host_id).revoke(payload.email)
	return ApiResult(None, status=204)
