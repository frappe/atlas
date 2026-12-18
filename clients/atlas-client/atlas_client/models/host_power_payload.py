from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset






T = TypeVar("T", bound="HostPowerPayload")



@_attrs_define
class HostPowerPayload:
    """ How to power off or reboot a host.

        Attributes:
            force (bool | Unset): Cut the power instead of asking the operating system. Use it for a host that hangs.
                Unsaved data is lost. A provider without a forced action does the normal one. Default: False.
     """

    force: bool | Unset = False





    def to_dict(self) -> dict[str, Any]:
        force = self.force


        field_dict: dict[str, Any] = {}

        field_dict.update({
        })
        if force is not UNSET:
            field_dict["force"] = force

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        force = d.pop("force", UNSET)

        host_power_payload = cls(
            force=force,
        )

        return host_power_payload

