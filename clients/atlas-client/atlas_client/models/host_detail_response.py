from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from typing import cast

if TYPE_CHECKING:
  from ..models.host_detail_response_tags import HostDetailResponseTags
  from ..models.host_size_response import HostSizeResponse





T = TypeVar("T", bound="HostDetailResponse")



@_attrs_define
class HostDetailResponse:
    """ One Metal host that the tenant manages.

        Attributes:
            id (str): Metal Server ID. Use it in the host routes.
            power_state (None | str): Live power state, such as `On`, `Off`, `PoweringOn` or `PoweringOff`. Null when Atlas
                cannot read it.
            private_ipv4_address (None | str): IPv4 address in the private network of the region.
            public_ipv4_address (None | str): Public IPv4 address of the host.
            size (HostSizeResponse): The hardware size of one Metal host.
            status (str): Host lifecycle state.
            tags (HostDetailResponseTags): Host tags as key-value pairs.
            title (str): Host name. People type it in `ssh <email>:<title>@warpgate.<domain>`.
            wireguard_ip_address (None | str): IPv6 address in the WireGuard network between hosts.
     """

    id: str
    power_state: None | str
    private_ipv4_address: None | str
    public_ipv4_address: None | str
    size: HostSizeResponse
    status: str
    tags: HostDetailResponseTags
    title: str
    wireguard_ip_address: None | str
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)





    def to_dict(self) -> dict[str, Any]:
        from ..models.host_detail_response_tags import HostDetailResponseTags # noqa: PLC0415
        from ..models.host_size_response import HostSizeResponse # noqa: PLC0415
        id = self.id

        power_state: None | str
        power_state = self.power_state

        private_ipv4_address: None | str
        private_ipv4_address = self.private_ipv4_address

        public_ipv4_address: None | str
        public_ipv4_address = self.public_ipv4_address

        size = self.size.to_dict()

        status = self.status

        tags = self.tags.to_dict()

        title = self.title

        wireguard_ip_address: None | str
        wireguard_ip_address = self.wireguard_ip_address


        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update({
            "id": id,
            "power_state": power_state,
            "private_ipv4_address": private_ipv4_address,
            "public_ipv4_address": public_ipv4_address,
            "size": size,
            "status": status,
            "tags": tags,
            "title": title,
            "wireguard_ip_address": wireguard_ip_address,
        })

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.host_detail_response_tags import HostDetailResponseTags # noqa: PLC0415
        from ..models.host_size_response import HostSizeResponse # noqa: PLC0415
        d = dict(src_dict)
        id = d.pop("id")

        def _parse_power_state(data: object) -> None | str:
            if data is None:
                return data
            return cast(None | str, data)

        power_state = _parse_power_state(d.pop("power_state"))


        def _parse_private_ipv4_address(data: object) -> None | str:
            if data is None:
                return data
            return cast(None | str, data)

        private_ipv4_address = _parse_private_ipv4_address(d.pop("private_ipv4_address"))


        def _parse_public_ipv4_address(data: object) -> None | str:
            if data is None:
                return data
            return cast(None | str, data)

        public_ipv4_address = _parse_public_ipv4_address(d.pop("public_ipv4_address"))


        size = HostSizeResponse.from_dict(d.pop("size"))




        status = d.pop("status")

        tags = HostDetailResponseTags.from_dict(d.pop("tags"))




        title = d.pop("title")

        def _parse_wireguard_ip_address(data: object) -> None | str:
            if data is None:
                return data
            return cast(None | str, data)

        wireguard_ip_address = _parse_wireguard_ip_address(d.pop("wireguard_ip_address"))


        host_detail_response = cls(
            id=id,
            power_state=power_state,
            private_ipv4_address=private_ipv4_address,
            public_ipv4_address=public_ipv4_address,
            size=size,
            status=status,
            tags=tags,
            title=title,
            wireguard_ip_address=wireguard_ip_address,
        )


        host_detail_response.additional_properties = d
        return host_detail_response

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
