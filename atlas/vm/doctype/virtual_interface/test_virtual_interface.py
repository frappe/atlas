import frappe
from frappe.model.naming import make_autoname
from frappe.tests import IntegrationTestCase

from atlas.atlas.core.mesh_address import get_virtual_machine_mesh_address
from atlas.operations.doctype.metal_server_drain.test_metal_server_drain import insert_server
from atlas.vm.core.models import MetalRecordCreateRequest
from atlas.vm.core.virtual_interface_service import VirtualInterfaceService


class TestVirtualInterface(IntegrationTestCase):
	def test_an_interface_and_a_virtual_machine_never_share_a_mesh_address(self) -> None:
		"""Both take numbers from the tenant's VM series, so the mesh address stays unique."""
		virtual_machine_name = make_autoname("vm-4242-.####")
		interface = frappe.new_doc("Virtual Interface", tenant_id=4242)
		interface.autoname()

		self.assertEqual(interface.name.removeprefix("vif-"), _next(virtual_machine_name.removeprefix("vm-")))
		self.assertNotEqual(
			get_virtual_machine_mesh_address(interface, 1),
			get_virtual_machine_mesh_address(
				frappe._dict(name=virtual_machine_name, tenant_id=4242, subnet_id=0), 1
			),
		)

	def test_only_the_tenant_of_a_ready_host_gets_an_interface(self) -> None:
		self.addCleanup(frappe.db.rollback)
		ready = {
			"is_externally_managed": 1,
			"managed_by_tenant_id": 7,
			"status": "Running",
			"is_provisioning_completed": 1,
		}
		for change, message in (
			({"is_externally_managed": 0}, "does not manage"),
			({"managed_by_tenant_id": 8}, "does not manage"),
			({"status": "Stopped"}, "not ready"),
			({"is_provisioning_completed": 0}, "not ready"),
			({"is_in_maintenance": 1}, "not ready"),
		):
			host = insert_server()
			frappe.db.set_value("Metal Server", host, ready | change)
			with self.subTest(change), self.assertRaisesRegex(frappe.ValidationError, message):
				VirtualInterfaceService.create(host, 7, MetalRecordCreateRequest())


def _next(tenant_and_number: str) -> str:
	tenant, number = tenant_and_number.split("-")
	return f"{tenant}-{int(number) + 1:04d}"
