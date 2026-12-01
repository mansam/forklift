package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/kubev2v/forklift/cmd/copy-appliance-template-uploader/settings"
	templatevsphere "github.com/kubev2v/forklift/pkg/copyappliancetemplate/vsphere"
	"github.com/kubev2v/forklift/pkg/lib/logging"
	libvsphere "github.com/kubev2v/forklift/pkg/lib/vsphere"
	"github.com/vmware/govmomi/vim25/types"
)

var Settings = &settings.Settings

var log = logging.WithName("copy-appliance-template-uploader")

func main() {
	Settings.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()

	err := run(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "copy-appliance-template-uploader: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	url := os.Getenv(settings.VCenterURL)
	log.Info("Connecting to vCenter", "url", url)
	gc, err := libvsphere.Connect(
		ctx,
		url,
		Settings.VCenter.User,
		Settings.VCenter.Password,
		Settings.VCenter.Thumbprint,
		Settings.VCenter.Insecure,
	)
	if err != nil {
		return err
	}
	client, err := templatevsphere.NewClient(gc)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close(ctx) }()

	opts := templatevsphere.ImportOptions{
		Placement: templatevsphere.Placement{
			Folder:    types.ManagedObjectReference{Type: "Folder", Value: Settings.Placement.Folder.ID},
			Datastore: types.ManagedObjectReference{Type: "Datastore", Value: Settings.Placement.Datastore.ID},
			Network:   types.ManagedObjectReference{Type: Settings.Placement.Network.Type, Value: Settings.Placement.Network.ID},
			Host:      types.ManagedObjectReference{Type: "HostSystem", Value: Settings.Placement.Host.ID},
			Pool:      types.ManagedObjectReference{Type: "ResourcePool", Value: Settings.Placement.ResourcePool.ID},
		},
		Name:               Settings.Name,
		VMDKPath:           Settings.RootDisk.VMDKPath,
		CPUs:               Settings.Resources.CPUs,
		MemoryMiB:          Settings.Resources.MemoryMiB,
		TemplateDiskHash:   Settings.Hashes.Content,
		TemplateConfigHash: Settings.Hashes.Config,
		BaseContainerImage: Settings.BaseContainerImage,
	}
	ref, err := client.ImportOVF(ctx, opts)
	if err != nil {
		return err
	}
	log.Info("Upload complete", "moref", ref.Moref)
	return nil
}
