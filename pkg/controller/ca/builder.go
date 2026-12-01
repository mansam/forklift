package ca

import (
	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/labeler"
	core "k8s.io/api/core/v1"
)

type Labeler struct {
	labeler.Labeler
}
type Builder struct {
	CopyAppliance *api.CopyAppliance
	Labeler
}

func (r *Builder) Secret() (secret *core.Secret) {
	return
}

/*

Clone an Appliance VM from the template
  The Appliance VM needs to be co-located with the source VM.
  Attach the source VM's disks
  ^ these things require the provider (source inventory and client to clone)
Wait for the VM to be available on the network
SSH into the Appliance VM and export the stuff
Wait for the exports to be ready
done

*/
