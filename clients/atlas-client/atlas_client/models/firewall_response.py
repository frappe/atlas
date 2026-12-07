from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..types import UNSET, Unset
from typing import cast

if TYPE_CHECKING:
  from ..models.firewall_rule_response import FirewallRuleResponse





T = TypeVar("T", bound="FirewallResponse")



@_attrs_define
class FirewallResponse:
    """ The complete desired firewall configuration.

        Attributes:
            enabled (bool): Whether the firewall enforces these rules.
            inbound (list[FirewallRuleResponse]): Inbound allow rules.
            outbound (list[FirewallRuleResponse]): Outbound allow rules.
            blocked_ports (list[str] | Unset): Ports or inclusive ranges dropped for TCP and UDP in both directions, even
                when the firewall is disabled.
     """

    enabled: bool
    inbound: list[FirewallRuleResponse]
    outbound: list[FirewallRuleResponse]
    blocked_ports: list[str] | Unset = UNSET
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)





    def to_dict(self) -> dict[str, Any]:
        from ..models.firewall_rule_response import FirewallRuleResponse # noqa: PLC0415
        enabled = self.enabled

        inbound = []
        for inbound_item_data in self.inbound:
            inbound_item = inbound_item_data.to_dict()
            inbound.append(inbound_item)



        outbound = []
        for outbound_item_data in self.outbound:
            outbound_item = outbound_item_data.to_dict()
            outbound.append(outbound_item)



        blocked_ports: list[str] | Unset = UNSET
        if not isinstance(self.blocked_ports, Unset):
            blocked_ports = self.blocked_ports




        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update({
            "enabled": enabled,
            "inbound": inbound,
            "outbound": outbound,
        })
        if blocked_ports is not UNSET:
            field_dict["blocked_ports"] = blocked_ports

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        from ..models.firewall_rule_response import FirewallRuleResponse # noqa: PLC0415
        d = dict(src_dict)
        enabled = d.pop("enabled")

        inbound = []
        _inbound = d.pop("inbound")
        for inbound_item_data in (_inbound):
            inbound_item = FirewallRuleResponse.from_dict(inbound_item_data)



            inbound.append(inbound_item)


        outbound = []
        _outbound = d.pop("outbound")
        for outbound_item_data in (_outbound):
            outbound_item = FirewallRuleResponse.from_dict(outbound_item_data)



            outbound.append(outbound_item)


        blocked_ports = cast(list[str], d.pop("blocked_ports", UNSET))


        firewall_response = cls(
            enabled=enabled,
            inbound=inbound,
            outbound=outbound,
            blocked_ports=blocked_ports,
        )


        firewall_response.additional_properties = d
        return firewall_response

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
