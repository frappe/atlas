from http import HTTPStatus
from typing import Any, cast
from urllib.parse import quote

import httpx

from ...client import AuthenticatedClient, Client
from ...types import Response, UNSET
from ... import errors

from ...models.api_error_response import ApiErrorResponse
from ...models.create_virtual_interface_payload import CreateVirtualInterfacePayload
from ...models.virtual_interface_response import VirtualInterfaceResponse
from typing import cast



def _get_kwargs(
    *,
    body: CreateVirtualInterfacePayload,
    x_tenant_id: int,

) -> dict[str, Any]:
    headers: dict[str, Any] = {}
    headers["X-Tenant-ID"] = str(x_tenant_id)




    

    

    _kwargs: dict[str, Any] = {
        "method": "post",
        "url": "/api/atlas/virtual-interfaces",
    }

    _kwargs["json"] = body.to_dict()

    headers["Content-Type"] = "application/json"

    _kwargs["headers"] = headers
    return _kwargs



def _parse_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> ApiErrorResponse | VirtualInterfaceResponse | None:
    if response.status_code == 202:
        response_202 = VirtualInterfaceResponse.from_dict(response.json())



        return response_202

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

    if response.status_code == 409:
        response_409 = ApiErrorResponse.from_dict(response.json())



        return response_409

    if response.status_code == 500:
        response_500 = ApiErrorResponse.from_dict(response.json())



        return response_500

    if client.raise_on_unexpected_status:
        raise errors.UnexpectedStatus(response.status_code, response.content)
    else:
        return None


def _build_response(*, client: AuthenticatedClient | Client, response: httpx.Response) -> Response[ApiErrorResponse | VirtualInterfaceResponse]:
    return Response(
        status_code=HTTPStatus(response.status_code),
        content=response.content,
        headers=response.headers,
        parsed=_parse_response(client=client, response=response),
    )


def sync_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: CreateVirtualInterfacePayload,
    x_tenant_id: int,

) -> Response[ApiErrorResponse | VirtualInterfaceResponse]:
    """ Create Virtual Interface

     Gives a process on a host that the tenant manages the network of a VM: a mesh address, routes, a
    firewall, throughput limits and public IP addresses. Atlas does not run the process. Run it in the
    network namespace `/run/netns/<id>`, for example with systemd `NetworkNamespacePath`.

    Only tenant 0 can set `is_privileged`, which lets the process reach every tenant through the mesh.

    Args:
        x_tenant_id (int):
        body (CreateVirtualInterfacePayload): Values that create one Virtual Interface.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ApiErrorResponse | VirtualInterfaceResponse]
     """


    kwargs = _get_kwargs(
        body=body,
x_tenant_id=x_tenant_id,

    )

    response = client.get_httpx_client().request(
        **kwargs,
    )

    return _build_response(client=client, response=response)

def sync(
    *,
    client: AuthenticatedClient | Client,
    body: CreateVirtualInterfacePayload,
    x_tenant_id: int,

) -> ApiErrorResponse | VirtualInterfaceResponse | None:
    """ Create Virtual Interface

     Gives a process on a host that the tenant manages the network of a VM: a mesh address, routes, a
    firewall, throughput limits and public IP addresses. Atlas does not run the process. Run it in the
    network namespace `/run/netns/<id>`, for example with systemd `NetworkNamespacePath`.

    Only tenant 0 can set `is_privileged`, which lets the process reach every tenant through the mesh.

    Args:
        x_tenant_id (int):
        body (CreateVirtualInterfacePayload): Values that create one Virtual Interface.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ApiErrorResponse | VirtualInterfaceResponse
     """


    return sync_detailed(
        client=client,
body=body,
x_tenant_id=x_tenant_id,

    ).parsed

async def asyncio_detailed(
    *,
    client: AuthenticatedClient | Client,
    body: CreateVirtualInterfacePayload,
    x_tenant_id: int,

) -> Response[ApiErrorResponse | VirtualInterfaceResponse]:
    """ Create Virtual Interface

     Gives a process on a host that the tenant manages the network of a VM: a mesh address, routes, a
    firewall, throughput limits and public IP addresses. Atlas does not run the process. Run it in the
    network namespace `/run/netns/<id>`, for example with systemd `NetworkNamespacePath`.

    Only tenant 0 can set `is_privileged`, which lets the process reach every tenant through the mesh.

    Args:
        x_tenant_id (int):
        body (CreateVirtualInterfacePayload): Values that create one Virtual Interface.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        Response[ApiErrorResponse | VirtualInterfaceResponse]
     """


    kwargs = _get_kwargs(
        body=body,
x_tenant_id=x_tenant_id,

    )

    response = await client.get_async_httpx_client().request(
        **kwargs
    )

    return _build_response(client=client, response=response)

async def asyncio(
    *,
    client: AuthenticatedClient | Client,
    body: CreateVirtualInterfacePayload,
    x_tenant_id: int,

) -> ApiErrorResponse | VirtualInterfaceResponse | None:
    """ Create Virtual Interface

     Gives a process on a host that the tenant manages the network of a VM: a mesh address, routes, a
    firewall, throughput limits and public IP addresses. Atlas does not run the process. Run it in the
    network namespace `/run/netns/<id>`, for example with systemd `NetworkNamespacePath`.

    Only tenant 0 can set `is_privileged`, which lets the process reach every tenant through the mesh.

    Args:
        x_tenant_id (int):
        body (CreateVirtualInterfacePayload): Values that create one Virtual Interface.

    Raises:
        errors.UnexpectedStatus: If the server returns an undocumented status code and Client.raise_on_unexpected_status is True.
        httpx.TimeoutException: If the request takes longer than Client.timeout.

    Returns:
        ApiErrorResponse | VirtualInterfaceResponse
     """


    return (await asyncio_detailed(
        client=client,
body=body,
x_tenant_id=x_tenant_id,

    )).parsed
