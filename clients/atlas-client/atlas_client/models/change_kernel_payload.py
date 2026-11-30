from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset







T = TypeVar("T", bound="ChangeKernelPayload")



@_attrs_define
class ChangeKernelPayload:
    """ The kernel that the virtual machine boots next.

        Attributes:
            kernel_id (str): ID of the kernel to boot.
     """

    kernel_id: str





    def to_dict(self) -> dict[str, Any]:
        kernel_id = self.kernel_id


        field_dict: dict[str, Any] = {}

        field_dict.update({
            "kernel_id": kernel_id,
        })

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        kernel_id = d.pop("kernel_id")

        change_kernel_payload = cls(
            kernel_id=kernel_id,
        )

        return change_kernel_payload

