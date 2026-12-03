from unittest.mock import patch

import frappe
from frappe.tests import IntegrationTestCase
from frappe.utils import get_user_by_email

from atlas.auth.user import ATLAS_ADMIN_ROLE, CENTRAL_TENANT_USER, _insert_api_user, ensure_tenant_user

TENANT_ID = "4242"
TENANT_EMAIL = f"tenant-{TENANT_ID}@atlas.local"


class TestTenantUser(IntegrationTestCase):
	def tearDown(self) -> None:
		for email in (TENANT_EMAIL, CENTRAL_TENANT_USER):
			if name := get_user_by_email(email):
				frappe.delete_doc("User", name, force=True, ignore_permissions=True)
		frappe.db.commit()  # nosemgrep

	def test_a_tenant_user_is_created_once(self) -> None:
		name = ensure_tenant_user(TENANT_ID)

		self.assertEqual(frappe.db.get_value("User", name, "email"), TENANT_EMAIL)
		self.assertIn(ATLAS_ADMIN_ROLE, frappe.get_roles(name))

		with patch("atlas.auth.user._insert_api_user") as insert:
			self.assertEqual(ensure_tenant_user(TENANT_ID), name)

		insert.assert_not_called()

	def test_a_concurrent_first_request_does_not_fail(self) -> None:
		def insert_in_another_request(email: str, first_name: str) -> None:
			_insert_api_user(email, first_name)
			frappe.db.commit()  # nosemgrep
			raise frappe.DuplicateEntryError("User", email)

		with patch("atlas.auth.user._insert_api_user", side_effect=insert_in_another_request):
			self.assertEqual(ensure_tenant_user(TENANT_ID), get_user_by_email(TENANT_EMAIL))

	def test_the_central_claim_creates_the_every_tenant_user(self) -> None:
		name = ensure_tenant_user("*")

		self.assertEqual(frappe.db.get_value("User", name, "email"), CENTRAL_TENANT_USER)
		self.assertIn(ATLAS_ADMIN_ROLE, frappe.get_roles(name))

	def test_a_padded_tenant_claim_reaches_the_same_user(self) -> None:
		self.assertEqual(ensure_tenant_user(f" {TENANT_ID} "), ensure_tenant_user(TENANT_ID))
