from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset
from typing import cast

if TYPE_CHECKING:
  from ..models.public_ip_response import PublicIPResponse
  from ..models.virtual_interface_response_tags import VirtualInterfaceResponseTags





T = TypeVar("T", bound="VirtualInterfaceResponse")



@_attrs_define
class VirtualInterfaceResponse:
    """ A stored Virtual Interface with the state its host last reported.

        Attributes:
            created_at (int): Creation time as Unix seconds.
            current_state (str): State the host last reported, or an Atlas transition state.
            host_id (str): Metal host that holds the network namespace.
            id (str): Virtual Interface ID.
            is_privileged (bool): Whether the process can reach every tenant through the mesh.
            is_termination_protected (bool): Whether deletion is blocked.
            network_namespace_path (str): Network namespace on the host that the process joins, such as with systemd
                `NetworkNamespacePath`. It exists when `current_state` is `running`.
            public_ipv4 (None | PublicIPResponse): Attached public IPv4 allocation, or null.
            public_ipv6 (None | PublicIPResponse): Attached public IPv6 allocation, or null.
            tags (VirtualInterfaceResponseTags): Resource tags as key-value pairs.
            tenant_id (int): Tenant that owns the Virtual Interface.
            subnet_id (int | Unset): Subnet in the tenant. Default: 0.
     """

    created_at: int
    current_state: str
    host_id: str
    id: str
    is_privileged: bool
    is_termination_protected: bool
    network_namespace_path: str
    public_ipv4: None | PublicIPResponse
    public_ipv6: None | PublicIPResponse
    tags: VirtualInterfaceResponseTags
    tenant_id: int
    subnet_id: int | Unset = 0
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)





    def to_dict(self) -> dict[str, Any]:
        from ..models.public_ip_response import PublicIPResponse # noqa: PLC0415
        from ..models.virtual_interface_response_tags import VirtualInterfaceResponseTags # noqa: PLC0415
        created_at = self.created_at

        current_state = self.current_state

        host_id = self.host_id

        id = self.id

        is_privileged = self.is_privileged

        is_termination_protected = self.is_termination_protected

        network_namespace_path = self.network_namespace_path

        public_ipv4: dict[str, Any] | None
        if isinstance(self.public_ipv4, PublicIPResponse):
            public_ipv4 = self.public_ipv4.to_dict()
        else:
            public_ipv4 = self.public_ipv4

        public_ipv6: dict[str, Any] | None
        if isinstance(self.public_ipv6, PublicIPResponse):
            public_ipv6 = self.public_ipv6.to_dict()
        else:
            public_ipv6 = self.public_ipv6

        tags = self.tags.to_dict()

        tenant_id = self.tenant_id

        subnet_id = self.subnet_id


        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update({
            "created_at": created_at,
            "current_state": current_state,
            "host_id": host_id,
            "id": id,
            "is_privileged": is_privileged,
            "is_termination_protected": is_termination_protected,
            "network_namespace_path": network_namespace_path,
            "public_ipv4": public_ipv4,
            "public_ipv6": public_ipv6,
            "tags": tags,
            "tenant_id": tenant_id,
        })
        if subnet_id is not UNSET:
            field_dict["subnet_id"] = subnet_id

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.public_ip_response import PublicIPResponse # noqa: PLC0415
        from ..models.virtual_interface_response_tags import VirtualInterfaceResponseTags # noqa: PLC0415
        d = dict(src_dict)
        created_at = d.pop("created_at")

        current_state = d.pop("current_state")

        host_id = d.pop("host_id")

        id = d.pop("id")

        is_privileged = d.pop("is_privileged")

        is_termination_protected = d.pop("is_termination_protected")

        network_namespace_path = d.pop("network_namespace_path")

        def _parse_public_ipv4(data: object) -> None | PublicIPResponse:
            if data is None:
                return data
            try:
                if not isinstance(data, dict):
                    raise TypeError()
                public_ipv4_type_0 = PublicIPResponse.from_dict(data)



                return public_ipv4_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(None | PublicIPResponse, data)

        public_ipv4 = _parse_public_ipv4(d.pop("public_ipv4"))


        def _parse_public_ipv6(data: object) -> None | PublicIPResponse:
            if data is None:
                return data
            try:
                if not isinstance(data, dict):
                    raise TypeError()
                public_ipv6_type_0 = PublicIPResponse.from_dict(data)



                return public_ipv6_type_0
            except (TypeError, ValueError, AttributeError, KeyError):
                pass
            return cast(None | PublicIPResponse, data)

        public_ipv6 = _parse_public_ipv6(d.pop("public_ipv6"))


        tags = VirtualInterfaceResponseTags.from_dict(d.pop("tags"))




        tenant_id = d.pop("tenant_id")

        subnet_id = d.pop("subnet_id", UNSET)

        virtual_interface_response = cls(
            created_at=created_at,
            current_state=current_state,
            host_id=host_id,
            id=id,
            is_privileged=is_privileged,
            is_termination_protected=is_termination_protected,
            network_namespace_path=network_namespace_path,
            public_ipv4=public_ipv4,
            public_ipv6=public_ipv6,
            tags=tags,
            tenant_id=tenant_id,
            subnet_id=subnet_id,
        )


        virtual_interface_response.additional_properties = d
        return virtual_interface_response

    @property
    def additional_keys(self) -> list[str]:
        return list(self.additional_properties.keys())

    def __getitem__(self, key: str) -> Any:
        return self.additional_properties[key]

    def __setitem__(self, key: str, value: Any) -> None:
        self.additional_properties[key] = value

    def __delitem__(self, key: str) -> None:
        del self.additional_properties[key]

    def __contains__(self, key: str) -> bool:
        return key in self.additional_properties
