from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.api_error_response import ApiErrorResponse
from ...models.host_response import HostResponse
from ...models.host_tags_payload import HostTagsPayload
from typing import cast



def _get_kwargs(
    host_id: str,
    *,
    body: HostTagsPayload,
    x_tenant_id: int,

) -> dict[str, Any]:
    headers: dict[str, Any] = {}
    headers["X-Tenant-ID"] = str(x_tenant_id)




    

    

    _kwargs: dict[str, Any] = {
        "method": "patch",
        "url": "/api/atlas/hosts/{host_id}/tags".format(host_id=quote(str(host_id), safe=""),),
    }

    _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> ApiErrorResponse | HostResponse | None:
    if response.status_code == 200:
        response_200 = HostResponse.from_dict(response.json())



        return response_200

    if response.status_code == 400:
        response_400 = ApiErrorResponse.from_dict(response.json())



        return response_400

    if response.status_code == 401:
        response_401 = ApiErrorResponse.from_dict(response.json())



        return response_401

    if response.status_code == 403:
        response_403 = ApiErrorResponse.from_dict(response.json())



        return response_403

    if response.status_code == 404:
        response_404 = ApiErrorResponse.from_dict(response.json())



        return response_404

    if response.status_code == 500:
        response_500 = ApiErrorResponse.from_dict(response.json())



        return response_500

    if client.raise_on_unexpected_status:
        raise errors.UnexpectedStatus(response.status_code, response.content)
    else:
        return None


def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[ApiErrorResponse | HostResponse]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    host_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: HostTagsPayload,
    x_tenant_id: int,

) -> Response[ApiErrorResponse | HostResponse]:
    """ Change host tags

     A value adds or changes a tag, and `null` removes it. Tags that the request does not name stay.

    Args:
        host_id (str):
        x_tenant_id (int):
        body (HostTagsPayload): The host tags to change.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ApiErrorResponse | HostResponse]
     """


    kwargs = _get_kwargs(
        host_id=host_id,
body=body,
x_tenant_id=x_tenant_id,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    host_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: HostTagsPayload,
    x_tenant_id: int,

) -> ApiErrorResponse | HostResponse | None:
    """ Change host tags

     A value adds or changes a tag, and `null` removes it. Tags that the request does not name stay.

    Args:
        host_id (str):
        x_tenant_id (int):
        body (HostTagsPayload): The host tags to change.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ApiErrorResponse | HostResponse
     """


    return sync_detailed(
        host_id=host_id,
client=client,
body=body,
x_tenant_id=x_tenant_id,

    ).parsed

async def asyncio_detailed(
    host_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: HostTagsPayload,
    x_tenant_id: int,

) -> Response[ApiErrorResponse | HostResponse]:
    """ Change host tags

     A value adds or changes a tag, and `null` removes it. Tags that the request does not name stay.

    Args:
        host_id (str):
        x_tenant_id (int):
        body (HostTagsPayload): The host tags to change.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ApiErrorResponse | HostResponse]
     """


    kwargs = _get_kwargs(
        host_id=host_id,
body=body,
x_tenant_id=x_tenant_id,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    host_id: str,
    *,
    client: AuthenticatedClient | Client,
    body: HostTagsPayload,
    x_tenant_id: int,

) -> ApiErrorResponse | HostResponse | None:
    """ Change host tags

     A value adds or changes a tag, and `null` removes it. Tags that the request does not name stay.

    Args:
        host_id (str):
        x_tenant_id (int):
        body (HostTagsPayload): The host tags to change.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ApiErrorResponse | HostResponse
     """


    return (await asyncio_detailed(
        host_id=host_id,
client=client,
body=body,
x_tenant_id=x_tenant_id,

    )).parsed
