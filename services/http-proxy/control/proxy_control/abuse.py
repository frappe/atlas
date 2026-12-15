import ipaddress


def is_client_key(key: str) -> bool:
	"""Report whether `key` is a client as OpenResty writes it: an IPv4 address, or an IPv6 /64 with 4 groups."""
	try:
		if "/" not in key:
			return str(ipaddress.IPv4Address(key)) == key
		network = ipaddress.IPv6Network(key)
	except ValueError:
		return False

	groups = network.network_address.exploded.split(":")[:4]
	return network.prefixlen == 64 and key == ":".join(f"{int(group, 16):x}" for group in groups) + "::/64"
