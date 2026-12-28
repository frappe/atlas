from __future__ import annotations

from collections.abc import Mapping
from typing import Any, TypeVar, BinaryIO, TextIO, TYPE_CHECKING, Generator

from attrs import define as _attrs_define
from attrs import field as _attrs_field

from ..types import UNSET, Unset

from ..models.console_token_response_mode import ConsoleTokenResponseMode
from ..types import UNSET, Unset
from typing import cast






T = TypeVar("T", bound="ConsoleTokenResponse")



@_attrs_define
class ConsoleTokenResponse:
    """ A single-use console token.

        Attributes:
            expires_in (int): Seconds until the token expires.
            mode (ConsoleTokenResponseMode): Console protocol opened by the token.
            token (str): Single-use console token.
            console_url (None | str | Unset): Page of the public console with the token in its fragment. Null when the
                region has no public console.
     """

    expires_in: int
    mode: ConsoleTokenResponseMode
    token: str
    console_url: None | str | Unset = UNSET
    additional_properties: dict[str, Any] = _attrs_field(init=False, factory=dict)





    def to_dict(self) -> dict[str, Any]:
        expires_in = self.expires_in

        mode = self.mode.value

        token = self.token

        console_url: None | str | Unset
        if isinstance(self.console_url, Unset):
            console_url = UNSET
        else:
            console_url = self.console_url


        field_dict: dict[str, Any] = {}
        field_dict.update(self.additional_properties)
        field_dict.update({
            "expires_in": expires_in,
            "mode": mode,
            "token": token,
        })
        if console_url is not UNSET:
            field_dict["console_url"] = console_url

        return field_dict



    @classmethod
    def from_dict(cls: type[T], src_dict: Mapping[str, Any]) -> T:
        d = dict(src_dict)
        expires_in = d.pop("expires_in")

        mode = ConsoleTokenResponseMode(d.pop("mode"))




        token = d.pop("token")

        def _parse_console_url(data: object) -> None | str | Unset:
            if data is None:
                return data
            if isinstance(data, Unset):
                return data
            return cast(None | str | Unset, data)

        console_url = _parse_console_url(d.pop("console_url", UNSET))


        console_token_response = cls(
            expires_in=expires_in,
            mode=mode,
            token=token,
            console_url=console_url,
        )


        console_token_response.additional_properties = d
        return console_token_response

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
