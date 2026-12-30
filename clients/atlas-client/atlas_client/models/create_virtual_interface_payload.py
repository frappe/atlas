from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset
from typing import cast

if TYPE_CHECKING:
  from ..models.create_virtual_interface_payload_tags import CreateVirtualInterfacePayloadTags
  from ..models.firewall_payload import FirewallPayload





T = TypeVar("T", bound="CreateVirtualInterfacePayload")



@_attrs_define
class CreateVirtualInterfacePayload:
    """ Values that create one Virtual Interface.

        Attributes:
            host_id (str): Externally managed host from the hosts route.
            firewall (FirewallPayload | Unset): The complete desired firewall configuration.
            ipv4_internet_access (bool | Unset): Reach the IPv4 internet through host NAT. A public IPv4 address needs it.
                Without it and without a public IPv6 address, only the mesh is reachable. Default: True.
            is_privileged (bool | Unset): Reach every tenant through the mesh. Only tenant 0 can set it. Default: False.
            is_termination_protected (bool | Unset): Whether deletion is blocked. Default: False.
            private_network_throughput_mibps (int | Unset): Private network throughput limit in MiB/s. Zero removes the
                limit. Default: 0.
            public_ipv4 (None | str | Unset): Reserved public IPv4 allocation ID, or null.
            public_ipv6 (None | str | Unset): Reserved public IPv6 allocation ID, or null.
            public_network_throughput_mibps (int | Unset): Public network throughput limit in MiB/s. Zero removes the limit.
                Default: 0.
            subnet_id (int | Unset): Subnet in the tenant. The mesh connects only the same subnet. It cannot change later.
                Default: 0.
            tags (CreateVirtualInterfacePayloadTags | Unset): Resource tags as key-value pairs.
     """

    host_id: str
    firewall: FirewallPayload | Unset = UNSET
    ipv4_internet_access: bool | Unset = True
    is_privileged: bool | Unset = False
    is_termination_protected: bool | Unset = False
    private_network_throughput_mibps: int | Unset = 0
    public_ipv4: None | str | Unset = UNSET
    public_ipv6: None | str | Unset = UNSET
    public_network_throughput_mibps: int | Unset = 0
    subnet_id: int | Unset = 0
    tags: CreateVirtualInterfacePayloadTags | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        from ..models.create_virtual_interface_payload_tags import CreateVirtualInterfacePayloadTags # noqa: PLC0415
        from ..models.firewall_payload import FirewallPayload # noqa: PLC0415
        host_id = self.host_id

        firewall: dict[str, Any] | Unset = UNSET
        if not isinstance(self.firewall, Unset):
            firewall = self.firewall.to_dict()

        ipv4_internet_access = self.ipv4_internet_access

        is_privileged = self.is_privileged

        is_termination_protected = self.is_termination_protected

        private_network_throughput_mibps = self.private_network_throughput_mibps

        public_ipv4: None | str | Unset
        if isinstance(self.public_ipv4, Unset):
            public_ipv4 = UNSET
        else:
            public_ipv4 = self.public_ipv4

        public_ipv6: None | str | Unset
        if isinstance(self.public_ipv6, Unset):
            public_ipv6 = UNSET
        else:
            public_ipv6 = self.public_ipv6

        public_network_throughput_mibps = self.public_network_throughput_mibps

        subnet_id = self.subnet_id

        tags: dict[str, Any] | Unset = UNSET
        if not isinstance(self.tags, Unset):
            tags = self.tags.to_dict()


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "host_id": host_id,
        })
        if firewall is not UNSET:
            field_dict["firewall"] = firewall
        if ipv4_internet_access is not UNSET:
            field_dict["ipv4_internet_access"] = ipv4_internet_access
        if is_privileged is not UNSET:
            field_dict["is_privileged"] = is_privileged
        if is_termination_protected is not UNSET:
            field_dict["is_termination_protected"] = is_termination_protected
        if private_network_throughput_mibps is not UNSET:
            field_dict["private_network_throughput_mibps"] = private_network_throughput_mibps
        if public_ipv4 is not UNSET:
            field_dict["public_ipv4"] = public_ipv4
        if public_ipv6 is not UNSET:
            field_dict["public_ipv6"] = public_ipv6
        if public_network_throughput_mibps is not UNSET:
            field_dict["public_network_throughput_mibps"] = public_network_throughput_mibps
        if subnet_id is not UNSET:
            field_dict["subnet_id"] = subnet_id
        if tags is not UNSET:
            field_dict["tags"] = tags

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.create_virtual_interface_payload_tags import CreateVirtualInterfacePayloadTags # noqa: PLC0415
        from ..models.firewall_payload import FirewallPayload # noqa: PLC0415
        d = dict(src_dict)
        host_id = d.pop("host_id")

        _firewall = d.pop("firewall", UNSET)
        firewall: FirewallPayload | Unset
        if isinstance(_firewall,  Unset):
            firewall = UNSET
        else:
            firewall = FirewallPayload.from_dict(_firewall)




        ipv4_internet_access = d.pop("ipv4_internet_access", UNSET)

        is_privileged = d.pop("is_privileged", UNSET)

        is_termination_protected = d.pop("is_termination_protected", UNSET)

        private_network_throughput_mibps = d.pop("private_network_throughput_mibps", UNSET)

        def _parse_public_ipv4(data: object) -> None | str | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            return cast(None | str | Unset, data)

        public_ipv4 = _parse_public_ipv4(d.pop("public_ipv4", UNSET))


        def _parse_public_ipv6(data: object) -> None | str | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            return cast(None | str | Unset, data)

        public_ipv6 = _parse_public_ipv6(d.pop("public_ipv6", UNSET))


        public_network_throughput_mibps = d.pop("public_network_throughput_mibps", UNSET)

        subnet_id = d.pop("subnet_id", UNSET)

        _tags = d.pop("tags", UNSET)
        tags: CreateVirtualInterfacePayloadTags | Unset
        if isinstance(_tags,  Unset):
            tags = UNSET
        else:
            tags = CreateVirtualInterfacePayloadTags.from_dict(_tags)




        create_virtual_interface_payload = cls(
            host_id=host_id,
            firewall=firewall,
            ipv4_internet_access=ipv4_internet_access,
            is_privileged=is_privileged,
            is_termination_protected=is_termination_protected,
            private_network_throughput_mibps=private_network_throughput_mibps,
            public_ipv4=public_ipv4,
            public_ipv6=public_ipv6,
            public_network_throughput_mibps=public_network_throughput_mibps,
            subnet_id=subnet_id,
            tags=tags,
        )

        return create_virtual_interface_payload

