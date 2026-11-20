package copyappliancetemplate

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	model "github.com/kubev2v/forklift/pkg/controller/provider/model/vsphere"
	"github.com/kubev2v/forklift/pkg/controller/provider/web"
	inv "github.com/kubev2v/forklift/pkg/controller/provider/web/vsphere"
	"github.com/kubev2v/forklift/pkg/controller/validation"
	"github.com/kubev2v/forklift/pkg/copyappliancetemplate/vsphere"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

type placementIssue struct {
	condition string
	reason    string
	message   string
}

func (r placementIssue) Error() string { return r.message }

// PlacementBuilder selects vSphere objects for a template import.
type PlacementBuilder struct {
	Inventory web.Client
	Client    *vim25.Client
}

// Build resolves the selected paths and finds a host and pool for the import.
func (r *PlacementBuilder) Build(ctx context.Context, spec api.CopyApplianceTemplateSpec) (placement vsphere.Placement, err error) {
	ds, err := r.datastore(spec.Datastore)
	if err != nil {
		return
	}
	placement.Datastore = types.ManagedObjectReference{Type: "Datastore", Value: ds.ID}
	placement.FreeBytes = ds.Free
	placement.Network, err = r.network(spec.Network)
	if err != nil {
		return
	}
	folder, err := r.folder(spec.Folder)
	if err != nil {
		return
	}
	placement.Folder = types.ManagedObjectReference{Type: "Folder", Value: folder.ID}
	placement.FolderPath = folder.Path
	placement.Host, placement.Pool, err = r.hostAndPool(ctx, placement.Datastore, placement.Network)
	if err != nil {
		err = liberr.Wrap(err, fmt.Sprintf("import placement for datastore %q and network %q", spec.Datastore, spec.Network))
	}
	return
}

var allDetails = web.Param{Key: web.DetailParam, Value: "all"}

func (r *PlacementBuilder) datastore(selection string) (ds inv.Datastore, err error) {
	var list []inv.Datastore
	err = r.Inventory.List(&list, allDetails, web.Param{Key: inv.NameParam, Value: path.Base(selection)})
	if err != nil {
		return
	}
	for _, ds = range list {
		if ds.Path != selection {
			continue
		}
		if !ds.Accessible || (ds.MaintenanceMode != "" && ds.MaintenanceMode != string(types.DatastoreSummaryMaintenanceModeStateNormal)) {
			err = placementIssue{datastoreNotValid, "NotAccessible", fmt.Sprintf("spec.datastore %q is not accessible in provider inventory.", selection)}
		}
		return
	}
	err = placementIssue{datastoreNotValid, validation.NotFound, fmt.Sprintf("spec.datastore %q not found in provider inventory.", selection)}
	return
}

func (r *PlacementBuilder) network(selection string) (network types.ManagedObjectReference, err error) {
	var list []inv.Network
	err = r.Inventory.List(&list, allDetails, web.Param{Key: inv.NameParam, Value: path.Base(selection)})
	if err != nil {
		return
	}
	for _, n := range list {
		if n.Path != selection {
			continue
		}
		switch n.Variant {
		case model.NetStandard:
			network.Type = "Network"
		case model.NetDvPortGroup:
			network.Type = "DistributedVirtualPortgroup"
		case model.OpaqueNetwork:
			network.Type = "OpaqueNetwork"
		default:
			err = placementIssue{networkNotValid, validation.TypeNotValid, fmt.Sprintf("spec.network %q is not a VM network.", selection)}
			return
		}
		network.Value = n.ID
		return
	}
	err = placementIssue{networkNotValid, validation.NotFound, fmt.Sprintf("spec.network %q not found in provider inventory.", selection)}
	return
}

// RootFolder resolves the VM root folder of the provider's datacenter.
func (r *PlacementBuilder) RootFolder() (folder inv.Folder, err error) {
	var list []inv.Datacenter
	err = r.Inventory.List(&list, allDetails)
	if err != nil {
		return
	}
	if len(list) != 1 {
		err = placementIssue{validation.ProviderNotValid, "InventoryNotScoped", "Template creation requires a datacenter-scoped provider inventory."}
		return
	}
	err = r.Inventory.Get(&folder, list[0].VMs.ID)
	if errors.As(err, &web.NotFoundError{}) {
		err = placementIssue{folderNotValid, validation.NotFound, "The provider's VM root folder was not found in inventory."}
	}
	return
}

func (r *PlacementBuilder) folder(selection string) (folder inv.Folder, err error) {
	folder, err = r.RootFolder()
	if err != nil || selection == "" || selection == folder.Path {
		return
	}
	if !strings.HasPrefix(selection, folder.Path+"/") {
		err = placementIssue{folderNotValid, validation.NotFound, fmt.Sprintf("spec.folder %q not found under %s.", selection, folder.Path)}
		return
	}
	var list []inv.Folder
	err = r.Inventory.List(&list, allDetails, web.Param{Key: inv.NameParam, Value: path.Base(selection)})
	if err != nil {
		return
	}
	for _, folder = range list {
		if folder.Path == selection {
			return
		}
	}
	err = placementIssue{folderNotValid, validation.NotFound, fmt.Sprintf("spec.folder %q not found in provider inventory.", selection)}
	return
}

func (r *PlacementBuilder) hostAndPool(ctx context.Context, ds, network types.ManagedObjectReference) (host, pool types.ManagedObjectReference, err error) {
	var hosts []inv.Host
	err = r.Inventory.List(&hosts, allDetails)
	if err != nil {
		return
	}
	var pools []inv.ResourcePool
	err = r.Inventory.List(&pools)
	if err != nil {
		return
	}
	var store mo.Datastore
	err = object.NewDatastore(r.Client, ds).Properties(ctx, ds, []string{"host"}, &store)
	if err != nil {
		err = liberr.Wrap(err, "datastore", ds.Value)
		return
	}
	for _, h := range hosts {
		if h.InMaintenanceMode || !hasRef(h.Datastores, ds.Value) || !hasRef(h.Networks, network.Value) {
			continue
		}
		if !writableMount(store.Host, h.ID) {
			continue
		}
		ref := types.ManagedObjectReference{Type: "HostSystem", Value: h.ID}
		var state mo.HostSystem
		err = object.NewHostSystem(r.Client, ref).Properties(ctx, ref, []string{"runtime"}, &state)
		if err != nil {
			err = liberr.Wrap(err, "host", h.ID)
			return
		}
		runtime := state.Runtime
		if runtime.InMaintenanceMode || runtime.ConnectionState != types.HostSystemConnectionStateConnected || runtime.PowerState != types.HostSystemPowerStatePoweredOn {
			continue
		}
		for _, p := range pools {
			if p.Parent.Kind == model.ClusterKind && p.Parent.ID == h.Cluster && p.Variant != model.VirtualApp {
				host = ref
				pool = types.ManagedObjectReference{Type: "ResourcePool", Value: p.ID}
				return
			}
		}
	}
	err = placementIssue{placementNotReady, "NoImportHost", "No available import host can access the selected datastore and network."}
	return
}

func hasRef(refs []model.Ref, id string) bool {
	for _, ref := range refs {
		if ref.ID == id {
			return true
		}
	}
	return false
}

func writableMount(mounts []types.DatastoreHostMount, host string) bool {
	for _, mount := range mounts {
		if mount.Key.Value != host {
			continue
		}
		m := mount.MountInfo
		if m.AccessMode == string(types.HostMountModeReadWrite) && (m.Mounted == nil || *m.Mounted) && (m.Accessible == nil || *m.Accessible) {
			return true
		}
	}
	return false
}
