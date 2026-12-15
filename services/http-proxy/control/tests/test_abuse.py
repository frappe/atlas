import pytest

from proxy_control.abuse import is_client_key


@pytest.mark.parametrize(
	("key", "is_valid"),
	[
		("203.0.113.7", True),
		("2001:db8:0:1::/64", True),
		("2001:db8:0:0::/64", True),
		("2001:db8::/64", False),
		("2001:0db8:0:1::/64", False),
		("2001:db8:0:1::/48", False),
		("2001:db8:0:1::1", False),
		("203.0.113.7/32", False),
		("../sites", False),
	],
)
def test_a_client_key_has_the_form_that_openresty_writes(key: str, is_valid: bool):
	assert is_client_key(key) is is_valid
