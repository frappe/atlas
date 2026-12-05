import frappe
from frappe.model.naming import make_autoname
from frappe.tests import IntegrationTestCase

from atlas.atlas.core.mesh_address import get_virtual_machine_mesh_address


class TestVirtualInterface(IntegrationTestCase):
	def test_an_interface_and_a_virtual_machine_never_share_a_mesh_address(self) -> None:
		"""Both take numbers from the tenant's VM series, so the mesh address stays unique."""
		virtual_machine_name = make_autoname("vm-4242-.####")
		interface = frappe.new_doc("Virtual Interface", tenant_id=4242)
		interface.autoname()

		self.assertEqual(interface.name.removeprefix("vif-"), _next(virtual_machine_name.removeprefix("vm-")))
		self.assertNotEqual(
			get_virtual_machine_mesh_address(interface, 1),
			get_virtual_machine_mesh_address(frappe._dict(name=virtual_machine_name, tenant_id=4242), 1),
		)


def _next(tenant_and_number: str) -> str:
	tenant, number = tenant_and_number.split("-")
	return f"{tenant}-{int(number) + 1:04d}"
