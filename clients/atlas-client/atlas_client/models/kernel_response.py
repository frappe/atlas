from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..models.kernel_response_architecture import KernelResponseArchitecture
from typing import cast






T = TypeVar("T", bound="KernelResponse")



@_attrs_define
class KernelResponse:
    """ A kernel that a virtual machine can boot.

        Attributes:
            architecture (KernelResponseArchitecture): CPU architecture.
            id (str): Kernel ID, which is its SHA-256 digest.
            size_mib (int): Kernel size in MiB.
            title (None | str): Display title, or null.
     """

    architecture: KernelResponseArchitecture
    id: str
    size_mib: int
    title: None | str
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)





    def to_dict(self) -> dict[str, Any]:
        architecture = self.architecture.value

        id = self.id

        size_mib = self.size_mib

        title: None | str
        title = self.title


        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update({
            "architecture": architecture,
            "id": id,
            "size_mib": size_mib,
            "title": title,
        })

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        architecture = KernelResponseArchitecture(d.pop("architecture"))




        id = d.pop("id")

        size_mib = d.pop("size_mib")

        def _parse_title(data: object) -> None | str:
            if data is None:
                return data
            return cast(None | str, data)

        title = _parse_title(d.pop("title"))


        kernel_response = cls(
            architecture=architecture,
            id=id,
            size_mib=size_mib,
            title=title,
        )


        kernel_response.additional_properties = d
        return kernel_response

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
