from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset







T = TypeVar("T", bound="AddressUpdate")



@_attrs_define
class AddressUpdate:
    """ One address for one site or custom domain.

        Attributes:
            address (str): The backend IPv6 address. For a site only, use `-` to stop its traffic, or an `https://` or
                `http://` URL to redirect every request to it with `302`.
     """

    address: str





    def to_dict(self) -> dict[str, Any]:
        address = self.address


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "address": address,
        })

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        address = d.pop("address")

        address_update = cls(
            address=address,
        )

        return address_update

