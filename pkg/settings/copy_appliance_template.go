package settings

// Env variables
const (
	CopyApplianceTemplateBaseDiskContainerImage = "COPY_APPLIANCE_TEMPLATE_BASE_DISK_CONTAINER_IMAGE"
	CopyApplianceTemplateBaseContainerImage     = "COPY_APPLIANCE_TEMPLATE_BASE_CONTAINER_IMAGE"
	CopyApplianceTemplateCPUs                   = "COPY_APPLIANCE_TEMPLATE_CPUS"
	CopyApplianceTemplateMemoryMiB              = "COPY_APPLIANCE_TEMPLATE_MEMORY_MIB"

	CopyApplianceTemplateBuilderImage          = "COPY_APPLIANCE_TEMPLATE_BUILDER_IMAGE"
	CopyApplianceTemplateBuildPodMemoryRequest = "COPY_APPLIANCE_TEMPLATE_BUILD_POD_MEMORY_REQUEST"
	CopyApplianceTemplateBuildPodMemoryLimit   = "COPY_APPLIANCE_TEMPLATE_BUILD_POD_MEMORY_LIMIT"
	CopyApplianceTemplateBuildPodCPURequest    = "COPY_APPLIANCE_TEMPLATE_BUILD_POD_CPU_REQUEST"
	CopyApplianceTemplateBuildPodCPULimit      = "COPY_APPLIANCE_TEMPLATE_BUILD_POD_CPU_LIMIT"
	CopyApplianceTemplateBuildPodEmptyDirLimit = "COPY_APPLIANCE_TEMPLATE_BUILD_POD_EMPTY_DIR_LIMIT"

	CopyApplianceTemplateName           = "COPY_APPLIANCE_TEMPLATE_NAME"
	CopyApplianceTemplateVMDKPath       = "COPY_APPLIANCE_TEMPLATE_VMDK_PATH"
	CopyApplianceTemplateContentHash    = "COPY_APPLIANCE_TEMPLATE_CONTENT_HASH"
	CopyApplianceTemplateConfigHash     = "COPY_APPLIANCE_TEMPLATE_CONFIG_HASH"
	CopyApplianceTemplateFolderID       = "COPY_APPLIANCE_TEMPLATE_FOLDER_ID"
	CopyApplianceTemplateDatastoreID    = "COPY_APPLIANCE_TEMPLATE_DATASTORE_ID"
	CopyApplianceTemplateNetworkID      = "COPY_APPLIANCE_TEMPLATE_NETWORK_ID"
	CopyApplianceTemplateNetworkType    = "COPY_APPLIANCE_TEMPLATE_NETWORK_TYPE"
	CopyApplianceTemplateHostID         = "COPY_APPLIANCE_TEMPLATE_HOST_ID"
	CopyApplianceTemplateResourcePoolID = "COPY_APPLIANCE_TEMPLATE_RESOURCE_POOL_ID"
	VCenterURL                          = "VCENTER_URL"
	VCenterUser                         = "VCENTER_USER"
	VCenterPassword                     = "VCENTER_PASSWORD"
	VCenterInsecure                     = "VCENTER_INSECURE"
	VCenterThumbprint                   = "VCENTER_THUMBPRINT"
)

// Defaults
const (
	DefaultCopyApplianceTemplateBuilderImage = "quay.io/kubev2v/copy-appliance-template-builder:latest"
	DefaultBuildPodMemoryLimit               = "8Gi"
	DefaultBuildPodMemoryRequest             = "2Gi"
	DefaultBuildPodCPULimit                  = "4"
	DefaultBuildPodCPURequest                = "500m"
	DefaultBuildPodEmptyDirLimit             = "0"
	DefaultBuildPodVMDKPath                  = "/work/disk-0.vmdk"
	DefaultBaseDiskContainerImage            = "registry.redhat.io/rhel9/rhel-guest-image:latest"
	DefaultCopyApplianceTemplateCPUs         = 2
	DefaultCopyApplianceTemplateMemoryMiB    = 4096
)

// CopyApplianceTemplate settings for the copy appliance template controller and build pod.
type CopyApplianceTemplate struct {
	BuildPod struct {
		Image     string
		Resources struct {
			CPU struct {
				Request string
				Limit   string
			}
			Memory struct {
				Request string
				Limit   string
			}
			EmptyDir struct {
				Limit string
			}
		}
	}
	BuilderImage           string
	BaseDiskContainerImage string
	TemplateCPUs           int
	TemplateMemoryMiB      int
}

func (r *CopyApplianceTemplate) Load() error {
	r.BuildPod.Image = Lookup(CopyApplianceTemplateBuilderImage, DefaultCopyApplianceTemplateBuilderImage)
	r.BuildPod.Resources.CPU.Request = Lookup(CopyApplianceTemplateBuildPodCPURequest, DefaultBuildPodCPURequest)
	r.BuildPod.Resources.CPU.Limit = Lookup(CopyApplianceTemplateBuildPodCPULimit, DefaultBuildPodCPULimit)
	r.BuildPod.Resources.Memory.Request = Lookup(CopyApplianceTemplateBuildPodMemoryRequest, DefaultBuildPodMemoryRequest)
	r.BuildPod.Resources.Memory.Limit = Lookup(CopyApplianceTemplateBuildPodMemoryLimit, DefaultBuildPodMemoryLimit)
	r.BuildPod.Resources.EmptyDir.Limit = Lookup(CopyApplianceTemplateBuildPodEmptyDirLimit, DefaultBuildPodEmptyDirLimit)

	r.BaseDiskContainerImage = Lookup(CopyApplianceTemplateBaseDiskContainerImage, DefaultBaseDiskContainerImage)

	r.TemplateCPUs = LookupInt(CopyApplianceTemplateCPUs, DefaultCopyApplianceTemplateCPUs)
	r.TemplateMemoryMiB = LookupInt(CopyApplianceTemplateMemoryMiB, DefaultCopyApplianceTemplateMemoryMiB)
	return nil
}
