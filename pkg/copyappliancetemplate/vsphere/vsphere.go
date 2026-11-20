package vsphere

import (
	"context"
	"fmt"
	"strings"

	"github.com/kubev2v/forklift/pkg/lib/logging"
	libvsphere "github.com/kubev2v/forklift/pkg/lib/vsphere"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
)

const (
	annotationPrefix             = "forklift.konveyor.io/copy-appliance-template-"
	DiskHashAnnotation           = annotationPrefix + "disk-hash"
	PlacementAnnotation          = annotationPrefix + "placement"
	ConfigHashAnnotation         = annotationPrefix + "config-hash"
	BaseContainerImageAnnotation = annotationPrefix + "base-container-image"
	ImportedAtAnnotation         = annotationPrefix + "imported-at"
	// Rough floor for a new template upload; the real size comes from the base image.
	DefaultTemplateDatastoreFreeBytes = 10 * 1024 * 1024 * 1024
)

var log = logging.WithName("copyappliancetemplate|vsphere")

var templateAnnotationKeys = []string{
	PlacementAnnotation,
	DiskHashAnnotation,
	ConfigHashAnnotation,
	BaseContainerImageAnnotation,
	ImportedAtAnnotation,
}

// Client wraps a shared vSphere Session with copyApplianceTemplate-specific helpers.
type Client struct {
	*libvsphere.Session
}

// VMRef holds a located virtual machine or template.
type VMRef = libvsphere.VMRef

// Placement identifies the inventory objects for a template import.
type Placement struct {
	FolderPath                             string
	FreeBytes                              int64
	Folder, Datastore, Network, Host, Pool types.ManagedObjectReference
}

// DiskAndNetwork identifies the placement inherited by appliances cloned from the template.
func (p Placement) DiskAndNetwork() string { return p.Datastore.String() + "," + p.Network.String() }

// NewClient wraps an existing govmomi session.
func NewClient(gc *govmomi.Client) (*Client, error) {
	s, err := libvsphere.NewSession(context.Background(), gc, true)
	if err != nil {
		return nil, err
	}
	return &Client{Session: s}, nil
}

// GetAnnotationMap reads forklift copyApplianceTemplate annotations from a VM/template.
func (c *Client) GetAnnotationMap(ctx context.Context, vm *object.VirtualMachine) (map[string]string, error) {
	var o mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"config"}, &o); err != nil {
		return nil, err
	}
	result := map[string]string{}
	if o.Config == nil {
		return result, nil
	}
	parseAnnotations(o.Config.Annotation, result)
	for _, extra := range o.Config.ExtraConfig {
		if val, ok := extra.(*types.OptionValue); ok {
			if strings.HasPrefix(val.Key, annotationPrefix) {
				result[val.Key] = fmt.Sprint(val.Value)
			}
		}
	}
	return result, nil
}

// SetAnnotationMap writes forklift copyApplianceTemplate annotations on a VM/template.
func (c *Client) SetAnnotationMap(ctx context.Context, vm *object.VirtualMachine, values map[string]string) error {
	var o mo.VirtualMachine
	if err := vm.Properties(ctx, vm.Reference(), []string{"config.template", "name"}, &o); err != nil {
		return err
	}
	isTemplate := o.Config != nil && o.Config.Template
	name := o.Name
	if name == "" {
		name = vm.Reference().Value
	}

	existing, err := c.GetAnnotationMap(ctx, vm)
	if err != nil {
		return err
	}
	for k, v := range values {
		existing[k] = v
	}
	spec := types.VirtualMachineConfigSpec{
		Annotation: encodeAnnotations(existing),
	}
	extraCount := 0
	// vCenter rejects ExtraConfig reconfigure on templates ("operation is not supported").
	if !isTemplate {
		extra := []types.BaseOptionValue{}
		for _, key := range templateAnnotationKeys {
			if v, ok := values[key]; ok {
				extra = append(extra, &types.OptionValue{Key: key, Value: v})
			}
		}
		spec.ExtraConfig = extra
		extraCount = len(extra)
	}
	log.V(1).Info("Setting annotations",
		"name", name,
		"moref", vm.Reference().Value,
		"isTemplate", isTemplate,
		"keys", len(values),
		"annotationBytes", len(spec.Annotation),
		"extraConfig", extraCount,
	)
	task, err := vm.Reconfigure(ctx, spec)
	if err != nil {
		return fmt.Errorf("reconfigure %s (isTemplate=%v): %w", name, isTemplate, err)
	}
	if err = task.Wait(ctx); err != nil {
		return fmt.Errorf("reconfigure task %s (isTemplate=%v): %w", name, isTemplate, err)
	}
	log.V(1).Info("Set annotations complete", "name", name, "moref", vm.Reference().Value)
	return nil
}

// ReconfigureTemplateHardware reconfigures a template via a brief VM conversion
// (vCenter rejects Reconfigure on templates).
func (c *Client) ReconfigureTemplateHardware(ctx context.Context, p Placement, vm *object.VirtualMachine, spec types.VirtualMachineConfigSpec) (err error) {
	pool := object.NewResourcePool(c.Client.Client, p.Pool)
	host := object.NewHostSystem(c.Client.Client, p.Host)
	if err = vm.MarkAsVirtualMachine(ctx, *pool, host); err != nil {
		return err
	}
	defer func() {
		if merr := vm.MarkAsTemplate(ctx); err == nil {
			err = merr
		}
	}()
	task, err := vm.Reconfigure(ctx, spec)
	if err != nil {
		return err
	}
	return task.Wait(ctx)
}

// SetDiskEnableUUID enables disk.EnableUUID so guests can read stable SCSI
// identifiers that match VMware backing.Uuid values.
func (c *Client) SetDiskEnableUUID(ctx context.Context, vm *object.VirtualMachine) error {
	log.V(1).Info("Enabling disk.EnableUUID", "moref", vm.Reference().Value)
	spec := types.VirtualMachineConfigSpec{
		ExtraConfig: []types.BaseOptionValue{
			&types.OptionValue{Key: "disk.EnableUUID", Value: "TRUE"},
		},
	}
	task, err := vm.Reconfigure(ctx, spec)
	if err != nil {
		return fmt.Errorf("enable disk.EnableUUID reconfigure %s: %w", vm.Reference().Value, err)
	}
	if err = task.Wait(ctx); err != nil {
		return fmt.Errorf("enable disk.EnableUUID task %s: %w", vm.Reference().Value, err)
	}
	log.V(1).Info("Enabled disk.EnableUUID", "moref", vm.Reference().Value)
	return nil
}

func parseAnnotations(annotation string, out map[string]string) {
	for _, line := range strings.Split(annotation, "\n") {
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			out[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
		}
	}
}

func encodeAnnotations(values map[string]string) string {
	lines := []string{}
	for _, key := range templateAnnotationKeys {
		if v, ok := values[key]; ok && v != "" {
			lines = append(lines, fmt.Sprintf("%s=%s", key, v))
		}
	}
	return strings.Join(lines, "\n")
}
