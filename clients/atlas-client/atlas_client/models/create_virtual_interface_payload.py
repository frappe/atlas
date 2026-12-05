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





T = TypeVar("T", bound="CreateVirtualInterfacePayload")



@_attrs_define
class CreateVirtualInterfacePayload:
    """ Values that create one Virtual Interface.

        Attributes:
            host_id (str): Metal host ID from the hosts route.
            is_privileged (bool | Unset): Whether the process can reach every tenant through the mesh. Default: False.
            is_termination_protected (bool | Unset): Whether deletion is blocked. Default: False.
            tags (CreateVirtualInterfacePayloadTags | Unset): Resource tags as key-value pairs.
     """

    host_id: str
    is_privileged: bool | Unset = False
    is_termination_protected: bool | Unset = False
    tags: CreateVirtualInterfacePayloadTags | Unset = UNSET





    def to_dict(self) -> dict[str, Any]:
        from ..models.create_virtual_interface_payload_tags import CreateVirtualInterfacePayloadTags # noqa: PLC0415
        host_id = self.host_id

        is_privileged = self.is_privileged

        is_termination_protected = self.is_termination_protected

        tags: dict[str, Any] | Unset = UNSET
        if not isinstance(self.tags, Unset):
            tags = self.tags.to_dict()


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "host_id": host_id,
        })
        if is_privileged is not UNSET:
            field_dict["is_privileged"] = is_privileged
        if is_termination_protected is not UNSET:
            field_dict["is_termination_protected"] = is_termination_protected
        if tags is not UNSET:
            field_dict["tags"] = tags

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.create_virtual_interface_payload_tags import CreateVirtualInterfacePayloadTags # noqa: PLC0415
        d = dict(src_dict)
        host_id = d.pop("host_id")

        is_privileged = d.pop("is_privileged", UNSET)

        is_termination_protected = d.pop("is_termination_protected", UNSET)

        _tags = d.pop("tags", UNSET)
        tags: CreateVirtualInterfacePayloadTags | Unset
        if isinstance(_tags,  Unset):
            tags = UNSET
        else:
            tags = CreateVirtualInterfacePayloadTags.from_dict(_tags)




        create_virtual_interface_payload = cls(
            host_id=host_id,
            is_privileged=is_privileged,
            is_termination_protected=is_termination_protected,
            tags=tags,
        )

        return create_virtual_interface_payload

