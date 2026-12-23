""" Contains all the data models used in inputs/outputs """

from .affinity_all_of_payload import AffinityAllOfPayload
from .affinity_any_of_payload import AffinityAnyOfPayload
from .affinity_rule_payload import AffinityRulePayload
from .affinity_rule_payload_operator import AffinityRulePayloadOperator
from .affinity_rule_payload_resource import AffinityRulePayloadResource
from .affinity_rule_payload_tags import AffinityRulePayloadTags
from .affinity_unsatisfied_error import AffinityUnsatisfiedError
from .api_error_detail import ApiErrorDetail
from .api_error_field import ApiErrorField
from .api_error_response import ApiErrorResponse
from .beacon_resource import BeaconResource
from .beacon_resource_list_response import BeaconResourceListResponse
from .capacity_unavailable_response import CapacityUnavailableResponse
from .capacity_unknown_error import CapacityUnknownError
from .change_kernel_payload import ChangeKernelPayload
from .configure_webhooks_payload import ConfigureWebhooksPayload
from .console_token_payload import ConsoleTokenPayload
from .console_token_payload_mode import ConsoleTokenPayloadMode
from .console_token_response import ConsoleTokenResponse
from .console_token_response_mode import ConsoleTokenResponseMode
from .create_virtual_interface_payload import CreateVirtualInterfacePayload
from .create_virtual_interface_payload_tags import CreateVirtualInterfacePayloadTags
from .create_virtual_machine_payload import CreateVirtualMachinePayload
from .create_virtual_machine_payload_metadata import CreateVirtualMachinePayloadMetadata
from .create_virtual_machine_payload_tags import CreateVirtualMachinePayloadTags
from .disk_update_payload import DiskUpdatePayload
from .dns_record_payload import DnsRecordPayload
from .dns_record_payload_type import DnsRecordPayloadType
from .download_image_artifact import DownloadImageArtifact
from .firewall_payload import FirewallPayload
from .firewall_response import FirewallResponse
from .firewall_rule_payload import FirewallRulePayload
from .firewall_rule_payload_protocol import FirewallRulePayloadProtocol
from .firewall_rule_response import FirewallRuleResponse
from .firewall_rule_response_protocol import FirewallRuleResponseProtocol
from .firewall_update_payload import FirewallUpdatePayload
from .health_check import HealthCheck
from .host_access_grant_payload import HostAccessGrantPayload
from .host_access_response import HostAccessResponse
from .host_access_revoke_payload import HostAccessRevokePayload
from .host_detail_response import HostDetailResponse
from .host_detail_response_tags import HostDetailResponseTags
from .host_power_payload import HostPowerPayload
from .host_response import HostResponse
from .host_response_tags import HostResponseTags
from .host_size_response import HostSizeResponse
from .host_tags_payload import HostTagsPayload
from .image_download_response import ImageDownloadResponse
from .image_download_response_artifact import ImageDownloadResponseArtifact
from .image_response import ImageResponse
from .image_response_architecture import ImageResponseArchitecture
from .image_response_image_type import ImageResponseImageType
from .image_response_status import ImageResponseStatus
from .image_response_tags import ImageResponseTags
from .investigation_payload import InvestigationPayload
from .investigation_payload_context_type_0 import InvestigationPayloadContextType0
from .investigation_response import InvestigationResponse
from .investigation_response_context_type_0 import InvestigationResponseContextType0
from .investigation_response_status import InvestigationResponseStatus
from .json_web_key import JSONWebKey
from .json_web_key_set_response import JSONWebKeySetResponse
from .kernel_response import KernelResponse
from .kernel_response_architecture import KernelResponseArchitecture
from .list_images_image_type_type_0 import ListImagesImageTypeType0
from .list_kernels_architecture_type_0 import ListKernelsArchitectureType0
from .list_public_ips_version_type_0 import ListPublicIpsVersionType0
from .memory_snapshot_configuration_payload import MemorySnapshotConfigurationPayload
from .metadata_replacement_payload import MetadataReplacementPayload
from .metadata_replacement_payload_metadata import MetadataReplacementPayloadMetadata
from .network_update_payload import NetworkUpdatePayload
from .out_of_capacity_error import OutOfCapacityError
from .page_host_response import PageHostResponse
from .page_image_response import PageImageResponse
from .page_kernel_response import PageKernelResponse
from .page_public_ip_response import PagePublicIPResponse
from .page_virtual_interface_response import PageVirtualInterfaceResponse
from .page_virtual_machine_list_response import PageVirtualMachineListResponse
from .placement_busy_error import PlacementBusyError
from .public_ip_assignment_payload import PublicIPAssignmentPayload
from .public_ip_response import PublicIPResponse
from .public_ip_response_delivery import PublicIPResponseDelivery
from .public_ip_response_status import PublicIPResponseStatus
from .public_ip_response_tags import PublicIPResponseTags
from .public_ip_response_version import PublicIPResponseVersion
from .reserve_public_ip_payload import ReservePublicIPPayload
from .reserve_public_ip_payload_version import ReservePublicIPPayloadVersion
from .resize_payload import ResizePayload
from .snapshot_payload import SnapshotPayload
from .snapshot_payload_image_type import SnapshotPayloadImageType
from .snapshot_payload_tags import SnapshotPayloadTags
from .ssh_keys_replacement_payload import SSHKeysReplacementPayload
from .termination_protection_payload import TerminationProtectionPayload
from .virtual_interface_detail_response import VirtualInterfaceDetailResponse
from .virtual_interface_detail_response_tags import VirtualInterfaceDetailResponseTags
from .virtual_interface_response import VirtualInterfaceResponse
from .virtual_interface_response_tags import VirtualInterfaceResponseTags
from .virtual_machine_compute import VirtualMachineCompute
from .virtual_machine_compute_usage import VirtualMachineComputeUsage
from .virtual_machine_detail_response import VirtualMachineDetailResponse
from .virtual_machine_detail_response_architecture import VirtualMachineDetailResponseArchitecture
from .virtual_machine_detail_response_tags import VirtualMachineDetailResponseTags
from .virtual_machine_disk import VirtualMachineDisk
from .virtual_machine_disk_usage import VirtualMachineDiskUsage
from .virtual_machine_guest import VirtualMachineGuest
from .virtual_machine_guest_filesystem import VirtualMachineGuestFilesystem
from .virtual_machine_guest_memory import VirtualMachineGuestMemory
from .virtual_machine_guest_metadata import VirtualMachineGuestMetadata
from .virtual_machine_guest_usage import VirtualMachineGuestUsage
from .virtual_machine_list_response import VirtualMachineListResponse
from .virtual_machine_list_response_architecture import VirtualMachineListResponseArchitecture
from .virtual_machine_list_response_tags import VirtualMachineListResponseTags
from .virtual_machine_metrics_response import VirtualMachineMetricsResponse
from .virtual_machine_metrics_sample import VirtualMachineMetricsSample
from .virtual_machine_network import VirtualMachineNetwork
from .virtual_machine_network_usage import VirtualMachineNetworkUsage
from .virtual_machine_response import VirtualMachineResponse
from .virtual_machine_response_architecture import VirtualMachineResponseArchitecture
from .virtual_machine_response_tags import VirtualMachineResponseTags
from .warpgate_sessions_close_payload import WarpgateSessionsClosePayload
from .webhook_configuration_response import WebhookConfigurationResponse

__all__ = (
    "AffinityAllOfPayload",
    "AffinityAnyOfPayload",
    "AffinityRulePayload",
    "AffinityRulePayloadOperator",
    "AffinityRulePayloadResource",
    "AffinityRulePayloadTags",
    "AffinityUnsatisfiedError",
    "ApiErrorDetail",
    "ApiErrorField",
    "ApiErrorResponse",
    "BeaconResource",
    "BeaconResourceListResponse",
    "CapacityUnavailableResponse",
    "CapacityUnknownError",
    "ChangeKernelPayload",
    "ConfigureWebhooksPayload",
    "ConsoleTokenPayload",
    "ConsoleTokenPayloadMode",
    "ConsoleTokenResponse",
    "ConsoleTokenResponseMode",
    "CreateVirtualInterfacePayload",
    "CreateVirtualInterfacePayloadTags",
    "CreateVirtualMachinePayload",
    "CreateVirtualMachinePayloadMetadata",
    "CreateVirtualMachinePayloadTags",
    "DiskUpdatePayload",
    "DnsRecordPayload",
    "DnsRecordPayloadType",
    "DownloadImageArtifact",
    "FirewallPayload",
    "FirewallResponse",
    "FirewallRulePayload",
    "FirewallRulePayloadProtocol",
    "FirewallRuleResponse",
    "FirewallRuleResponseProtocol",
    "FirewallUpdatePayload",
    "HealthCheck",
    "HostAccessGrantPayload",
    "HostAccessResponse",
    "HostAccessRevokePayload",
    "HostDetailResponse",
    "HostDetailResponseTags",
    "HostPowerPayload",
    "HostResponse",
    "HostResponseTags",
    "HostSizeResponse",
    "HostTagsPayload",
    "ImageDownloadResponse",
    "ImageDownloadResponseArtifact",
    "ImageResponse",
    "ImageResponseArchitecture",
    "ImageResponseImageType",
    "ImageResponseStatus",
    "ImageResponseTags",
    "InvestigationPayload",
    "InvestigationPayloadContextType0",
    "InvestigationResponse",
    "InvestigationResponseContextType0",
    "InvestigationResponseStatus",
    "JSONWebKey",
    "JSONWebKeySetResponse",
    "KernelResponse",
    "KernelResponseArchitecture",
    "ListImagesImageTypeType0",
    "ListKernelsArchitectureType0",
    "ListPublicIpsVersionType0",
    "MemorySnapshotConfigurationPayload",
    "MetadataReplacementPayload",
    "MetadataReplacementPayloadMetadata",
    "NetworkUpdatePayload",
    "OutOfCapacityError",
    "PageHostResponse",
    "PageImageResponse",
    "PageKernelResponse",
    "PagePublicIPResponse",
    "PageVirtualInterfaceResponse",
    "PageVirtualMachineListResponse",
    "PlacementBusyError",
    "PublicIPAssignmentPayload",
    "PublicIPResponse",
    "PublicIPResponseDelivery",
    "PublicIPResponseStatus",
    "PublicIPResponseTags",
    "PublicIPResponseVersion",
    "ReservePublicIPPayload",
    "ReservePublicIPPayloadVersion",
    "ResizePayload",
    "SnapshotPayload",
    "SnapshotPayloadImageType",
    "SnapshotPayloadTags",
    "SSHKeysReplacementPayload",
    "TerminationProtectionPayload",
    "VirtualInterfaceDetailResponse",
    "VirtualInterfaceDetailResponseTags",
    "VirtualInterfaceResponse",
    "VirtualInterfaceResponseTags",
    "VirtualMachineCompute",
    "VirtualMachineComputeUsage",
    "VirtualMachineDetailResponse",
    "VirtualMachineDetailResponseArchitecture",
    "VirtualMachineDetailResponseTags",
    "VirtualMachineDisk",
    "VirtualMachineDiskUsage",
    "VirtualMachineGuest",
    "VirtualMachineGuestFilesystem",
    "VirtualMachineGuestMemory",
    "VirtualMachineGuestMetadata",
    "VirtualMachineGuestUsage",
    "VirtualMachineListResponse",
    "VirtualMachineListResponseArchitecture",
    "VirtualMachineListResponseTags",
    "VirtualMachineMetricsResponse",
    "VirtualMachineMetricsSample",
    "VirtualMachineNetwork",
    "VirtualMachineNetworkUsage",
    "VirtualMachineResponse",
    "VirtualMachineResponseArchitecture",
    "VirtualMachineResponseTags",
    "WarpgateSessionsClosePayload",
    "WebhookConfigurationResponse",
)
