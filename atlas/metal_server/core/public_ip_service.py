from __future__ import annotations

import ipaddress
import random
from typing import TYPE_CHECKING, cast
from uuid import UUID

import frappe
from frappe import _

from atlas.atlas.core.exceptions import AtlasUserError
from atlas.atlas.core.mesh_address import get_virtual_machine_mesh_address
from atlas.metal_server.doctype.public_ip_allocation.public_ip_allocation import UNOWNED_TENANT_ID
from atlas.service.core.ipv6_router.address import get_routed_ipv6
from atlas.vm.core.models import (
	IPV4_INTERNET_DESTINATION,
	IPV6_INTERNET_DESTINATION,
	ROUTE_VIA_HOST,
	Route,
)
from atlas.vm.core.placement.transaction import use_read_committed

if TYPE_CHECKING:
	from atlas.metal_server.doctype.public_ip_allocation.public_ip_allocation import (
		AllocationIntent,
		PublicIPAllocation,
	)
	from atlas.metal_server.doctype.public_ip_pool.public_ip_pool import PublicIPPool
	from atlas.vm.core.metal_record_document import MetalRecordDocument

AUTO_ALLOCATION = "auto"
ALLOCATION_BATCH_SIZE = 1_000
ALLOCATION_REPLENISH_THRESHOLD = ALLOCATION_BATCH_SIZE // 5
CLAIM_CANDIDATES = 8
# Longer than one Metal request, so the IPv4 and IPv6 attach jobs of one VM do not fail each other.
ATTACH_CHANGE_LOCK_TIMEOUT_SECONDS = 90


class PublicIPError(AtlasUserError):
	http_status_code = 409


class PublicIPPoolEmpty(PublicIPError):
	code = "public_ip_pool_empty"


class PublicIPAlreadyAttached(PublicIPError):
	code = "public_ip_already_attached"


class PublicIPAllocationInUse(PublicIPError):
	code = "public_ip_allocation_in_use"


class PublicIPIntentInProgress(PublicIPError):
	code = "public_ip_intent_in_progress"


class IPv4InternetAccessRequired(PublicIPError):
	code = "ipv4_internet_access_required"


class UnsupportedIPReservation(AtlasUserError):
	code = "unsupported_ip_reservation"
	http_status_code = 400

	def __init__(self) -> None:
		super().__init__(_("Atlas cannot reserve a routed IPv6 address. Attach IPv6 with auto instead."))


class UnsupportedIPv6Block(AtlasUserError):
	code = "unsupported_ipv6_block"
	http_status_code = 400


class InvalidIPSelector(AtlasUserError):
	code = "invalid_ip_selector"
	http_status_code = 400


class PublicIPNotFound(AtlasUserError):
	code = "public_ip_not_found"
	http_status_code = 404


class PublicIPService:
	"""Allocate public prefixes and reconcile the network of their Virtual Machine or Virtual Interface."""

	@use_read_committed
	def reserve(self, tenant_id: int, version: int) -> PublicIPAllocation:
		return self.reserve_from_pool(self._select_direct_pool(version), tenant_id)

	@use_read_committed
	def reserve_from_pool(self, pool: PublicIPPool, tenant_id: int) -> PublicIPAllocation:
		if pool.is_routed:
			raise UnsupportedIPReservation()
		allocation = self._claim_direct_allocation(pool, tenant_id, is_reserved=True)
		allocation.save(ignore_permissions=True)
		return allocation

	@use_read_committed
	def attach(self, record: MetalRecordDocument, version: int, selector: str) -> PublicIPAllocation:
		is_creation = bool(record.is_draft)
		record = frappe.get_doc(record.doctype, record.name, for_update=True)
		if not is_creation:
			record.ensure_not_migrating()
			record.validate_network_change()
			if version == 4 and not self._has_ipv4_internet_access(record):
				raise IPv4InternetAccessRequired(
					_("Turn on IPv4 internet access before you attach a public IPv4 address.")
				)
		if selector != AUTO_ALLOCATION:
			try:
				UUID(selector)
			except (TypeError, ValueError) as error:
				raise InvalidIPSelector(_("Public IP must be auto or a reserved public IP UUID.")) from error
		existing = self.get_allocation(record, version)
		if existing:
			if selector == existing.name or selector == AUTO_ALLOCATION:
				if existing.status == "Detaching":
					raise PublicIPIntentInProgress(_("This public IP address is detaching."))
				return existing
			raise PublicIPAlreadyAttached(
				_("Detach the current public IPv{0} before you attach another one.").format(version)
			)

		locked = self._lock_selected_allocation(record, version, selector)
		locked.begin_attach(
			frappe.scrub(record.doctype),
			cast(str, record.name),
			cast(str, record.server),
			record.tenant_id,
		)
		return locked

	def detach(self, record: MetalRecordDocument, version: int) -> PublicIPAllocation | None:
		record = frappe.get_doc(record.doctype, record.name, for_update=True)
		record.ensure_not_migrating()
		record.validate_network_change()
		allocation = self.get_allocation(record, version)
		if not allocation:
			return None
		allocation.begin_detach()
		return allocation

	def _has_ipv4_internet_access(self, record: MetalRecordDocument) -> bool:
		return Route(IPV4_INTERNET_DESTINATION, ROUTE_VIA_HOST) in record.network.get_routes()

	def release(self, record: MetalRecordDocument) -> list[PublicIPAllocation]:
		"""Set a detach intent for every public IP of a record that is going away."""
		names = frappe.get_all(
			"Public IP Allocation", filters={frappe.scrub(record.doctype): record.name}, pluck="name"
		)
		allocations = [frappe.get_doc("Public IP Allocation", name) for name in names]
		for allocation in allocations:
			allocation.begin_detach()
		return allocations

	def get_allocation(self, record: MetalRecordDocument, version: int) -> PublicIPAllocation | None:
		name = frappe.db.get_value("Public IP Allocation", self._get_filters(record, version))
		return frappe.get_doc("Public IP Allocation", name) if name else None

	def get_prefix(self, record: MetalRecordDocument, version: int) -> str:
		"""Return the public prefix that Atlas assigned, or an empty string."""
		return frappe.db.get_value("Public IP Allocation", self._get_filters(record, version), "prefix") or ""

	def get_routed_ipv6(self, record: MetalRecordDocument) -> str:
		"""Return the public IPv6 address that arrives through an IPv6 router, or an empty string."""
		allocation = frappe.db.get_value(
			"Public IP Allocation", self._get_filters(record, 6), ["prefix", "pool"], as_dict=True
		)
		if not allocation or not frappe.db.get_value("Public IP Pool", allocation.pool, "gateway"):
			return ""
		return allocation.prefix.partition("/")[0]

	def _get_filters(self, record: MetalRecordDocument, version: int) -> dict[str, str]:
		return {frappe.scrub(record.doctype): cast(str, record.name), "version": str(version)}

	def apply_intent(self, allocation: PublicIPAllocation, intent: AllocationIntent) -> None:
		if not intent.attached_record or not intent.server:
			raise ValueError(
				"An allocation intent needs a Virtual Machine or Virtual Interface and a Metal Server"
			)
		pool: PublicIPPool = frappe.get_doc("Public IP Pool", intent.pool)
		record: MetalRecordDocument = frappe.get_doc(*intent.attached_record)
		if intent.status == "Attaching":
			if record.is_draft and not record.metal_service.get_information():
				# The create request is still in flight. The pending reconciliation retries.
				return
			self._apply_attach(pool, record, intent.prefix, intent.server)
			self._complete_attach(allocation.name, intent.version)
			return

		self._apply_detach(pool, record)
		if pool.source == "Provider" and not pool.is_routed:
			pool.begin_provider_detach()
			pool.reconcile()
		self._complete_detach(allocation.name, intent.version, pool.is_routed, intent.is_reserved)

	def _lock_selected_allocation(
		self, record: MetalRecordDocument, version: int, selector: str
	) -> PublicIPAllocation:
		if selector == AUTO_ALLOCATION:
			locked = self._automatic_allocation(record, version)
		else:
			locked = self._owned_reserved_allocation(selector, record.tenant_id, version)
			self._validate_ipv6_block(record, locked)
		if locked.status not in {"Available", "Reserved"} or locked.attached_record:
			raise PublicIPAllocationInUse(_("This public IP is not available."))
		return locked

	def _automatic_allocation(self, record: MetalRecordDocument, version: int) -> PublicIPAllocation:
		if version == 6 and frappe.get_single("Atlas Settings").use_ipv6_router_for_auto_assignment:
			pool = self._select_routed_pool(record)
			return self._create_routed_allocation(pool, record)
		is_block_allowed = version == 4 or record.is_ipv6_block_supported
		pool = self._select_direct_pool(version, is_block_allowed=is_block_allowed)
		return self._claim_direct_allocation(pool, record.tenant_id, is_reserved=False)

	def _select_direct_pool(self, version: int, *, is_block_allowed: bool = True) -> PublicIPPool:
		filters = {"version": str(version), "enabled": 1, "gateway": ["is", "not set"]}
		if not is_block_allowed:
			filters["allocation_prefix_length"] = 128
		return self._random_pool(frappe.get_all("Public IP Pool", filters=filters, pluck="name"))

	def _select_routed_pool(self, record: MetalRecordDocument) -> PublicIPPool:
		pool_names = frappe.get_all(
			"Public IP Pool",
			filters={"version": "6", "enabled": 1, "gateway": ["is", "set"]},
			pluck="name",
		)
		active: list[PublicIPPool] = []
		local: list[PublicIPPool] = []
		for name in pool_names:
			pool: PublicIPPool = frappe.get_doc("Public IP Pool", name)
			router = frappe.db.get_value(
				"IPv6 Router Server", pool.gateway, ["status", "server"], as_dict=True
			)
			if not router or router.status != "Active":
				continue
			active.append(pool)
			if router.server == record.server:
				local.append(pool)
		if local:
			return random.choice(local)
		if active:
			return random.choice(active)
		raise PublicIPPoolEmpty(_("No active routed IPv6 pool has capacity."))

	def _random_pool(self, pool_names: list[str]) -> PublicIPPool:
		random.shuffle(pool_names)
		for name in pool_names:
			pool: PublicIPPool = frappe.get_doc("Public IP Pool", name)
			if self._pool_has_capacity(pool):
				return pool
		raise PublicIPPoolEmpty(_("No compatible public IP pool has capacity."))

	def _pool_has_capacity(self, pool: PublicIPPool) -> bool:
		if frappe.db.exists("Public IP Allocation", {"pool": pool.name, "status": "Available"}):
			return True
		return int(pool.next_allocation_offset or 0) < pool.network.num_addresses // (
			1 << (pool.network.max_prefixlen - pool.allocation_prefix_length)
		)

	def _claim_direct_allocation(
		self, pool: PublicIPPool, tenant_id: int, *, is_reserved: bool
	) -> PublicIPAllocation:
		allocation = self._lock_random_available(pool.name)
		if not allocation:
			# The pool lock serializes growth. Wait for free rows that other claims hold, so the pool
			# reports empty only when no free row remains.
			pool = frappe.get_doc("Public IP Pool", pool.name, for_update=True)
			name = frappe.db.sql_list(
				"""SELECT name FROM `tabPublic IP Allocation`
				WHERE pool = %s AND status = 'Available' LIMIT 1 FOR UPDATE""",
				(pool.name,),
			)
			allocation = frappe.get_doc("Public IP Allocation", name[0]) if name else self._create_next(pool)
		allocation.tenant_id = tenant_id
		allocation.is_reserved = int(is_reserved)
		allocation.status = "Reserved" if is_reserved else "Available"
		return allocation

	def _lock_random_available(self, pool_name: str) -> PublicIPAllocation | None:
		"""Lock a random free allocation of the pool. Rows that other claims hold are skipped, not awaited."""
		# A locking ORDER BY RAND() locks every free row, so the random pick is a plain read.
		candidates = frappe.db.sql_list(
			"""SELECT name FROM `tabPublic IP Allocation`
			WHERE pool = %s AND status = 'Available' ORDER BY RAND() LIMIT %s""",
			(pool_name, CLAIM_CANDIDATES),
		)
		if not candidates:
			return None
		name = frappe.db.sql_list(
			"""SELECT name FROM `tabPublic IP Allocation`
			WHERE name IN %s AND status = 'Available' LIMIT 1 FOR UPDATE SKIP LOCKED""",
			(candidates,),
		)
		return frappe.get_doc("Public IP Allocation", name[0]) if name else None

	def _create_next(self, pool: PublicIPPool) -> PublicIPAllocation:
		offset = int(pool.next_allocation_offset or 0)
		allocation_size = 1 << (pool.network.max_prefixlen - pool.allocation_prefix_length)
		if offset >= pool.network.num_addresses // allocation_size:
			raise PublicIPPoolEmpty(_("Public IP Pool {0} is empty.").format(pool.name))
		address = int(pool.network.network_address) + offset * allocation_size
		prefix = ipaddress.ip_network((address, pool.allocation_prefix_length))
		allocation: PublicIPAllocation = frappe.get_doc(
			{
				"doctype": "Public IP Allocation",
				"pool": pool.name,
				"prefix": str(prefix),
				"version": pool.version,
				"status": "Available",
				"tenant_id": UNOWNED_TENANT_ID,
			}
		)
		allocation.flags.created_by_public_ip_allocator = True
		allocation.insert(ignore_permissions=True)
		pool.db_set("next_allocation_offset", str(offset + 1), update_modified=False)
		pool.next_allocation_offset = str(offset + 1)
		return allocation

	def _create_routed_allocation(
		self, pool: PublicIPPool, record: MetalRecordDocument
	) -> PublicIPAllocation:
		prefix = f"{get_routed_ipv6(pool.prefix, get_virtual_machine_mesh_address(record))}/128"
		if frappe.db.exists("Public IP Allocation", {"prefix": prefix}):
			raise RuntimeError(f"Routed public IPv6 collision for {prefix}")
		allocation: PublicIPAllocation = frappe.get_doc(
			{
				"doctype": "Public IP Allocation",
				"pool": pool.name,
				"prefix": prefix,
				"version": "6",
				"status": "Available",
				"tenant_id": UNOWNED_TENANT_ID,
			}
		)
		allocation.flags.created_by_public_ip_allocator = True
		allocation.insert(ignore_permissions=True)
		return allocation

	def _owned_reserved_allocation(self, name: str, tenant_id: int, version: int) -> PublicIPAllocation:
		try:
			allocation: PublicIPAllocation = frappe.get_doc("Public IP Allocation", name, for_update=True)
		except frappe.DoesNotExistError as error:
			raise PublicIPNotFound(_("The public IP does not exist.")) from error
		if (
			allocation.tenant_id != tenant_id
			or allocation.version != str(version)
			or not allocation.is_reserved
			or allocation.is_routed
		):
			raise PublicIPNotFound(_("The public IP does not exist."))
		return allocation

	def _validate_ipv6_block(self, record: MetalRecordDocument, allocation: PublicIPAllocation) -> None:
		if allocation.version != "6" or allocation.prefix.endswith("/128") or record.is_ipv6_block_supported:
			return
		raise UnsupportedIPv6Block(
			_("A {0} cannot use an IPv6 block. Attach a single IPv6 address.").format(record.doctype)
		)

	def _apply_attach(
		self, pool: PublicIPPool, record: MetalRecordDocument, prefix: str, server: str
	) -> None:
		network = record.network
		with network.service.change_lock("network", ATTACH_CHANGE_LOCK_TIMEOUT_SECONDS):
			if pool.is_routed:
				router = frappe.get_doc("IPv6 Router Server", pool.gateway)
				route = Route(IPV6_INTERNET_DESTINATION, router.wireguard_mesh_ipv6)
				network.write({"routes": network.get_routes_with(route)})
				return

			if pool.source == "Provider":
				self._move_provider_pool(pool, server)
				pool.begin_provider_attach(server)
				pool.reconcile()
				pool.reload()
			# Replies from a public address leave through the host uplink.
			address = str(ipaddress.ip_network(prefix).network_address)
			if pool.version == "4":
				route = Route(IPV4_INTERNET_DESTINATION, ROUTE_VIA_HOST)
				network.write(
					{"public_ipv4": pool.host_address or address, "routes": network.get_routes_with(route)}
				)
			else:
				route = Route(IPV6_INTERNET_DESTINATION, ROUTE_VIA_HOST)
				network.write({"public_ipv6": prefix, "routes": network.get_routes_with(route)})

	def _move_provider_pool(self, pool: PublicIPPool, server: str) -> None:
		if pool.provider_status != "Attached" or pool.attached_server == server:
			return
		provider = frappe.get_single("Atlas Settings").server_provider_controller
		provider.detach_public_ip_address(
			pool.provider_resource_id,
			pool.host_address,
			frappe.get_doc("Metal Server", pool.attached_server),
		)
		pool.db_set({"provider_status": "Available", "attached_server": None, "host_address": None})
		pool.reload()

	def _apply_detach(self, pool: PublicIPPool, record: MetalRecordDocument) -> None:
		if record.is_terminating:
			return
		network = record.network
		with network.service.change_lock("network"):
			# A record that Metal does not hold has no network to change.
			if not network.service.get_information():
				return
			if pool.is_routed:
				network.write({"routes": network.get_routes_without(IPV6_INTERNET_DESTINATION)})
			elif pool.version == "4":
				network.write({"public_ipv4": ""})
			else:
				network.write(
					{"public_ipv6": "", "routes": network.get_routes_without(IPV6_INTERNET_DESTINATION)}
				)

	def _complete_attach(self, name: str, intent_version: int) -> None:
		allocation = frappe.qb.DocType("Public IP Allocation")
		(
			frappe.qb.update(allocation)
			.set(allocation.status, "Attached")
			.set(allocation.failure_message, None)
			.where(allocation.name == name)
			.where(allocation.intent_version == intent_version)
		).run()

	def _complete_detach(self, name: str, intent_version: int, is_routed: bool, is_reserved: bool) -> None:
		current = frappe.db.get_value(
			"Public IP Allocation", name, ["intent_version", "status", "tenant_id"], as_dict=True
		)
		if not current or current.intent_version != intent_version or current.status != "Detaching":
			return
		if is_routed:
			frappe.db.set_value(
				"Public IP Allocation",
				name,
				{
					"status": "Available",
					"tenant_id": UNOWNED_TENANT_ID,
					"virtual_machine": None,
					"virtual_interface": None,
					"server": None,
				},
				update_modified=False,
			)
			frappe.delete_doc("Public IP Allocation", name, ignore_permissions=True, delete_permanently=True)
			return
		values = {
			"status": "Reserved" if is_reserved else "Available",
			"tenant_id": current.tenant_id if is_reserved else UNOWNED_TENANT_ID,
			"virtual_machine": None,
			"virtual_interface": None,
			"server": None,
			"failure_message": None,
		}
		frappe.db.set_value("Public IP Allocation", name, values, update_modified=False)


def replenish_direct_allocations() -> None:
	for name in frappe.get_all(
		"Public IP Pool",
		filters={"enabled": 1, "gateway": ["is", "not set"], "source": "Static"},
		pluck="name",
	):
		pool: PublicIPPool = frappe.get_doc("Public IP Pool", name, for_update=True)
		if not pool.enabled or pool.is_routed or pool.source == "Provider":
			continue
		available = frappe.db.count("Public IP Allocation", {"pool": pool.name, "status": "Available"})
		if available <= ALLOCATION_REPLENISH_THRESHOLD:
			_generate_available_allocations(pool, ALLOCATION_BATCH_SIZE)


def generate_available_allocations(pool_name: str, limit: int = ALLOCATION_BATCH_SIZE) -> int:
	"""Create the next direct allocation records and return the number created."""
	pool: PublicIPPool = frappe.get_doc("Public IP Pool", pool_name, for_update=True)
	if pool.is_routed:
		raise ValueError("Routed pools create allocations when a VM requests IPv6")
	if pool.source == "Provider":
		raise ValueError("Provider pools create allocations when an address is requested")
	return _generate_available_allocations(pool, limit)


def _generate_available_allocations(pool: PublicIPPool, limit: int) -> int:
	service = PublicIPService()
	created = 0
	for _allocation_index in range(min(max(int(limit), 0), ALLOCATION_BATCH_SIZE)):
		try:
			service._create_next(pool)
		except PublicIPPoolEmpty:
			break
		created += 1
	return created
