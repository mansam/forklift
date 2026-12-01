package vsphere

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	templateovf "github.com/kubev2v/forklift/pkg/copyappliancetemplate/ovf"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/vmware/govmomi/nfc"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// ImportOptions configures OVF import into vCenter.
type ImportOptions struct {
	Placement
	Name      string
	VMDKPath  string
	CPUs      int
	MemoryMiB int
	// Template hashes and BaseContainerImage are stamped on the imported VM
	// before it is marked as a template (vCenter rejects some reconfigure ops on templates).
	TemplateDiskHash   string
	TemplateConfigHash string
	BaseContainerImage string
}

// ImportOVF builds an OVF descriptor and imports the VMDK as a template.
func (c *Client) ImportOVF(ctx context.Context, opts ImportOptions) (vmRef *VMRef, err error) {
	f, err := os.Open(opts.VMDKPath)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	defer func() { _ = f.Close() }()
	stat, err := f.Stat()
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	streamSize := stat.Size()
	vmdkFileName := filepath.Base(opts.VMDKPath)
	diskCapacity, _ := templateovf.DiskCapacity(opts.VMDKPath)

	log.Info("Importing template",
		"name", opts.Name,
		"vmdk", opts.VMDKPath,
		"streamSize", streamSize,
		"capacity", diskCapacity,
		"folder", opts.Folder,
		"datastore", opts.Datastore,
		"network", opts.Network,
		"cpus", opts.CPUs,
		"memoryMiB", opts.MemoryMiB,
	)
	descriptor, err := templateovf.Descriptor(templateovf.DescriptorOptions{
		Name:         opts.Name,
		Network:      "appliance",
		CPUs:         opts.CPUs,
		MemoryMiB:    opts.MemoryMiB,
		StreamSize:   streamSize,
		DiskCapacity: diskCapacity,
		VMDKFileName: vmdkFileName,
		DiskHash:     opts.TemplateDiskHash,
	})
	if err != nil {
		return
	}

	folder := object.NewFolder(c.Client.Client, opts.Folder)
	pool := object.NewResourcePool(c.Client.Client, opts.Pool)
	host := object.NewHostSystem(c.Client.Client, opts.Host)
	params := &types.OvfCreateImportSpecParams{
		EntityName:       opts.Name,
		DiskProvisioning: string(types.OvfCreateImportSpecParamsDiskProvisioningTypeThin),
		HostSystem:       &opts.Host,
		NetworkMapping:   []types.OvfNetworkMapping{{Name: "appliance", Network: opts.Network}},
	}

	req := types.CreateImportSpec{
		This:          *c.Client.ServiceContent.OvfManager,
		OvfDescriptor: descriptor,
		ResourcePool:  opts.Pool,
		Datastore:     opts.Datastore,
		Cisp:          params,
	}
	log.V(1).Info("Creating import spec")
	res, err := methods.CreateImportSpec(ctx, c.Client.Client, &req)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	if len(res.Returnval.Error) > 0 {
		err = liberr.New(fmt.Sprintf("create import spec: %s", res.Returnval.Error))
		return
	}
	log.V(1).Info("Import spec ready", "fileItems", len(res.Returnval.FileItem))

	log.V(1).Info("Starting NFC lease", "host", opts.Host)
	lease, err := pool.ImportVApp(ctx, res.Returnval.ImportSpec, folder, host)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	info, err := lease.Wait(ctx, res.Returnval.FileItem)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	log.V(1).Info("NFC lease ready", "uploadItems", len(info.Items))
	if len(info.Items) == 0 {
		err = liberr.New("nfc lease returned no upload items")
		return
	}

	updater := lease.StartUpdater(ctx, info)
	defer updater.Done()

	for _, item := range info.Items {
		if !strings.HasSuffix(strings.ToLower(item.Path), ".vmdk") {
			continue
		}
		method := "POST"
		if item.Create {
			method = "PUT"
		}
		log.V(1).Info("Uploading VMDK",
			"path", item.Path,
			"bytes", streamSize,
			"method", method,
			"create", item.Create,
			"url", item.URL,
		)
		err = uploadLeaseFile(ctx, c, item, f, streamSize)
		if err != nil {
			_ = lease.Abort(ctx, nil)
			return
		}
		log.V(1).Info("Uploaded VMDK", "path", item.Path)
		break
	}
	log.V(1).Info("Completing NFC lease")
	err = lease.Complete(ctx)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}

	vmRef = &VMRef{
		Name:  opts.Name,
		Moref: info.Entity.Value,
		VM:    object.NewVirtualMachine(c.Client.Client, info.Entity),
	}
	log.V(1).Info("Located imported object", "name", vmRef.Name, "moref", vmRef.Moref)
	// rhel-guest-image is built for BIOS boot; forcing EFI here leaves the guest
	// with no EFI boot loader and clones land in the Boot Manager.
	err = c.SetDiskEnableUUID(ctx, vmRef.VM)
	if err != nil {
		err = liberr.Wrap(fmt.Errorf("enable disk.EnableUUID on %s: %w", vmRef.Moref, err))
		return
	}
	if opts.TemplateDiskHash != "" || opts.TemplateConfigHash != "" {
		log.V(1).Info("Stamping template metadata before mark-as-template", "moref", vmRef.Moref)
		stamp := map[string]string{
			PlacementAnnotation:  opts.DiskAndNetwork(),
			ImportedAtAnnotation: time.Now().UTC().Format(time.RFC3339),
		}
		if opts.TemplateDiskHash != "" {
			stamp[DiskHashAnnotation] = opts.TemplateDiskHash
		}
		if opts.TemplateConfigHash != "" {
			stamp[ConfigHashAnnotation] = opts.TemplateConfigHash
		}
		if opts.BaseContainerImage != "" {
			stamp[BaseContainerImageAnnotation] = opts.BaseContainerImage
		}
		if err = c.SetAnnotationMap(ctx, vmRef.VM, stamp); err != nil {
			err = liberr.Wrap(fmt.Errorf("stamp template metadata on %s: %w", vmRef.Moref, err))
			return
		}
	}
	log.Info("Marking as template", "name", opts.Name, "moref", vmRef.Moref)
	err = vmRef.VM.MarkAsTemplate(ctx)
	if err != nil {
		err = liberr.Wrap(fmt.Errorf("mark %s as template: %w", vmRef.Moref, err))
		return
	}
	log.Info("Template ready", "name", opts.Name, "moref", vmRef.Moref)
	return
}

func uploadLeaseFile(ctx context.Context, c *Client, item nfc.FileItem, f io.Reader, size int64) (err error) {
	opts := soap.Upload{
		Progress: item,
	}
	if size > 0 {
		opts.ContentLength = size
	}
	if item.Create {
		opts.Method = "PUT"
		opts.Headers = map[string]string{"Overwrite": "t"}
	} else {
		opts.Method = "POST"
		opts.Type = "application/x-vnd.vmware-streamVmdk"
	}
	err = c.Client.Upload(ctx, f, item.URL, &opts)
	if err != nil {
		err = liberr.Wrap(fmt.Errorf("nfc upload to %s: %w", item.URL, err))
		return
	}
	return
}
