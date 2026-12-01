package settings

import "github.com/kubev2v/forklift/pkg/settings"

// Env variables
const (
	CopyApplianceTemplateName               = "COPY_APPLIANCE_TEMPLATE_NAME"
	CopyApplianceTemplateCPUs               = "COPY_APPLIANCE_TEMPLATE_CPUS"
	CopyApplianceTemplateMemoryMiB          = "COPY_APPLIANCE_TEMPLATE_MEMORY_MIB"
	CopyApplianceTemplateBaseContainerImage = "COPY_APPLIANCE_TEMPLATE_BASE_CONTAINER_IMAGE"
	CopyApplianceTemplateVMDKPath           = "COPY_APPLIANCE_TEMPLATE_VMDK_PATH"
	CopyApplianceTemplateContentHash        = "COPY_APPLIANCE_TEMPLATE_CONTENT_HASH"
	CopyApplianceTemplateConfigHash         = "COPY_APPLIANCE_TEMPLATE_CONFIG_HASH"

	CopyApplianceTemplateFolderID       = "COPY_APPLIANCE_TEMPLATE_FOLDER_ID"
	CopyApplianceTemplateDatastoreID    = "COPY_APPLIANCE_TEMPLATE_DATASTORE_ID"
	CopyApplianceTemplateNetworkID      = "COPY_APPLIANCE_TEMPLATE_NETWORK_ID"
	CopyApplianceTemplateNetworkType    = "COPY_APPLIANCE_TEMPLATE_NETWORK_TYPE"
	CopyApplianceTemplateHostID         = "COPY_APPLIANCE_TEMPLATE_HOST_ID"
	CopyApplianceTemplateResourcePoolID = "COPY_APPLIANCE_TEMPLATE_RESOURCE_POOL_ID"

	VCenterURL        = "VCENTER_URL"
	VCenterUser       = "VCENTER_USER"
	VCenterPassword   = "VCENTER_PASSWORD"
	VCenterInsecure   = "VCENTER_INSECURE"
	VCenterThumbprint = "VCENTER_THUMBPRINT"
)

// Defaults
const (
	DefaultVMDKPath      = "/work/disk-0.vmdk"
	DefaultCPUs      int = 2
	DefaultMemoryMiB int = 4096
)

var Settings = CopyApplianceTemplateUploaderSettings{}

type CopyApplianceTemplateUploaderSettings struct {
	Name               string
	BaseContainerImage string
	RootDisk           struct {
		VMDKPath string
	}
	Resources struct {
		CPUs      int
		MemoryMiB int
	}
	Placement struct {
		Datastore struct {
			ID string
		}
		Folder struct {
			ID string
		}
		Host struct {
			ID string
		}
		Network struct {
			ID   string
			Type string
		}
		ResourcePool struct {
			ID string
		}
	}
	Hashes struct {
		Config  string
		Content string
	}
	VCenter struct {
		URL        string
		User       string
		Password   string
		Insecure   bool
		Thumbprint string
	}
}

func (r *CopyApplianceTemplateUploaderSettings) Load() {
	r.Name = settings.Lookup(CopyApplianceTemplateName, "")
	r.BaseContainerImage = settings.Lookup(CopyApplianceTemplateBaseContainerImage, "")

	r.RootDisk.VMDKPath = settings.Lookup(CopyApplianceTemplateVMDKPath, DefaultVMDKPath)
	r.Resources.CPUs = settings.LookupInt(CopyApplianceTemplateCPUs, DefaultCPUs)
	r.Resources.MemoryMiB = settings.LookupInt(CopyApplianceTemplateMemoryMiB, DefaultMemoryMiB)

	r.Placement.Datastore.ID = settings.Lookup(CopyApplianceTemplateDatastoreID, "")
	r.Placement.Folder.ID = settings.Lookup(CopyApplianceTemplateFolderID, "")
	r.Placement.Host.ID = settings.Lookup(CopyApplianceTemplateHostID, "")
	r.Placement.Network.ID = settings.Lookup(CopyApplianceTemplateNetworkID, "")
	r.Placement.Network.Type = settings.Lookup(CopyApplianceTemplateNetworkType, "")
	r.Placement.ResourcePool.ID = settings.Lookup(CopyApplianceTemplateResourcePoolID, "")

	r.Hashes.Config = settings.Lookup(CopyApplianceTemplateConfigHash, "")
	r.Hashes.Content = settings.Lookup(CopyApplianceTemplateContentHash, "")

	r.VCenter.URL = settings.Lookup(VCenterURL, "")
	r.VCenter.User = settings.Lookup(VCenterUser, "")
	r.VCenter.Password = settings.Lookup(VCenterPassword, "")
	r.VCenter.Thumbprint = settings.Lookup(VCenterThumbprint, "")
	r.VCenter.Insecure = settings.LookupBool(VCenterInsecure, false)
}
