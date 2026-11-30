import frappe
from frappe.tests import IntegrationTestCase

from atlas.api.routes.kernels import list_kernels
from atlas.api.tests.test_support import TENANT_ID, api_request, call_route
from atlas.vm.doctype.virtual_machine_kernel.test_virtual_machine_kernel import insert_kernel


class TestKernelList(IntegrationTestCase):
	def list_ids(self, **query: str) -> set[str]:
		"""Return the kernel IDs that a tenant can list."""
		with api_request(
			"GET", "/api/atlas/kernels", tenant_id=TENANT_ID, query_string={"limit": "100", **query}
		):
			status, body = call_route(list_kernels)

		self.assertEqual(status, 200)
		return {item["id"] for item in body["items"]}

	def test_architecture_narrows_the_list(self) -> None:
		amd64 = insert_kernel()
		arm64 = insert_kernel("d" * 64)
		frappe.db.set_value("Virtual Machine Kernel", arm64, "architecture", "arm64")

		self.assertTrue({amd64, arm64} <= self.list_ids())
		self.assertIn(arm64, self.list_ids(architecture="arm64"))
		self.assertNotIn(amd64, self.list_ids(architecture="arm64"))

	def test_a_tag_filter_is_refused(self) -> None:
		with api_request("GET", "/api/atlas/kernels", tenant_id=TENANT_ID, query_string={"tag": "os:Ubuntu"}):
			status, _ = call_route(list_kernels)

		self.assertEqual(status, 400)
