from __future__ import annotations

from typing import Any

import frappe

from atlas.api.core.base import Page, build_page
from atlas.api.core.docs import api_docs
from atlas.api.models import KernelListQuery, KernelResponse
from atlas.api.router import kernels
from atlas.auth.identity import get_current_tenant_id


@kernels.get("")
@api_docs()
def list_kernels(query: KernelListQuery) -> Page[KernelResponse]:
	"""List kernels.

	Returns every kernel that a virtual machine can boot, in title order. Pass `architecture` to narrow them. Pass a kernel `id` to the change kernel action.
	"""
	get_current_tenant_id()
	filters: dict[str, Any] = {}
	if query.architecture:
		filters["architecture"] = query.architecture
	rows = frappe.get_all(
		"Virtual Machine Kernel",
		filters=filters,
		fields=["name", "title", "architecture", "size_mib"],
		order_by="title asc, name asc",
		offset=query.offset,
		limit=query.fetch_limit,
	)
	return build_page(
		[
			KernelResponse(id=row.name, title=row.title, architecture=row.architecture, size_mib=row.size_mib)
			for row in rows
		],
		query,
	)
