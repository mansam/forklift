package plan

import (
	"context"
	"errors"
	"fmt"
	"sort"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	adapter "github.com/kubev2v/forklift/pkg/controller/plan/adapter/vsphere"
	plancontext "github.com/kubev2v/forklift/pkg/controller/plan/context"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload"
	"github.com/kubev2v/forklift/pkg/controller/provider/web"
	"github.com/kubev2v/forklift/pkg/controller/provider/web/vsphere"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	libref "github.com/kubev2v/forklift/pkg/lib/ref"
	"github.com/kubev2v/forklift/pkg/settings"
	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Condition type reported when the api clone method lacks host credentials.
const HostCredentialsNotReady = "HostCredentialsNotReady"

// validateHostCredentials checks that every ESXi host that could perform a
// copy-offload clone has a Ready Host CR carrying SDK credentials.
//
// This only applies to the "api" clone method. Unlike the VIB and SSH methods,
// it issues CopyVirtualDisk against the ESXi host itself -- the same call made
// through vCenter copies the data but does not offload to VAAI XCOPY -- so the
// populator must be able to log in to that host directly.
func (r *Reconciler) validateHostCredentials(ctx *plancontext.Context) error {
	plan := ctx.Plan

	sourceProvider := plan.Provider.Source
	if sourceProvider == nil || sourceProvider.Type() != api.VSphere {
		plan.Status.DeleteCondition(HostCredentialsNotReady)
		return nil
	}
	if !r.planUsesVSphereXcopyPopulator(plan) {
		plan.Status.DeleteCondition(HostCredentialsNotReady)
		return nil
	}
	if sourceProvider.Spec.Settings[api.ESXiCloneMethod] != api.ESXiCloneMethodAPI {
		plan.Status.DeleteCondition(HostCredentialsNotReady)
		return nil
	}

	hostIDs, err := r.hostsRequiringCredentials(ctx)
	if err != nil {
		return err
	}

	if len(hostIDs) == 0 {
		plan.Status.DeleteCondition(HostCredentialsNotReady)
		return nil
	}
	readyHosts, err := r.readyHostCRs(ctx)
	if err != nil {
		return err
	}

	var problems []string
	for _, hostID := range hostIDs {
		if hostID == "" {
			problems = append(problems, "the ESXi host for a selected disk could not be determined")
			continue
		}
		if readyHosts[hostID] == nil {
			problems = append(problems, fmt.Sprintf("id:%s no enrolled Ready Host with a dedicated complete login", hostID))
		}
	}

	if len(problems) == 0 {
		plan.Status.DeleteCondition(HostCredentialsNotReady)
		return nil
	}

	sort.Strings(problems)
	plan.Status.SetCondition(libcnd.Condition{
		Type:     HostCredentialsNotReady,
		Status:   True,
		Reason:   NotValid,
		Category: api.CategoryCritical,
		Message: fmt.Sprintf(
			"The 'esxiCloneMethod' setting on provider '%s' is '%s', which performs the copy through the ESXi host's own API and therefore needs credentials for each host that may run a copy. See the Items field for the hosts that are not ready.",
			sourceProvider.Name, api.ESXiCloneMethodAPI),
		Suggestion: fmt.Sprintf("Enroll the source Provider and a Ready Host for each listed ESXi host in the installation namespace '%s'. Set spec.ipAddress to the host SDK address. Reference a separate Secret there containing both 'user' and 'password'. Do not reuse the Provider or array login.", settings.ControllerNamespace()),
		Items:      problems,
	})

	return nil
}

// hostsRequiringCredentials returns the IDs of every ESXi host that could be
// asked to perform a clone for this plan.
//
// Each selected disk uses its mapping's dedicated migration hosts, when set,
// or the VM's current host. Unused mappings do not require credentials.
func (r *Reconciler) hostsRequiringCredentials(ctx *plancontext.Context) ([]string, error) {
	plan := ctx.Plan
	ids := map[string]bool{}

	for i := range plan.Spec.VMs {
		ref := &plan.Spec.VMs[i].Ref
		if ref.NotSet() {
			continue
		}
		v, pErr := ctx.Source.Inventory.VM(ref)
		if pErr != nil {
			// VM validation reports missing and ambiguous refs.
			if errors.As(pErr, &web.NotFoundError{}) || errors.As(pErr, &web.RefNotUniqueError{}) {
				continue
			}
			return nil, liberr.Wrap(pErr)
		}
		if vm, ok := v.(*vsphere.VM); ok {
			builder := &adapter.Builder{Context: ctx}
			hosts, err := builder.HostIDsForCopy(vm)
			if err != nil {
				return nil, liberr.Wrap(err)
			}
			for _, host := range hosts {
				ids[host] = true
			}
		}
	}

	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// readyHostCRs returns the Ready Host CRs of the plan's source provider, keyed
// by inventory host ID.
func (r *Reconciler) readyHostCRs(ctx *plancontext.Context) (map[string]*api.Host, error) {
	list := &api.HostList{}
	err := offload.LiveReader(r).List(
		context.TODO(),
		list,
		&client.ListOptions{Namespace: ctx.Plan.Provider.Source.Namespace},
	)
	if err != nil {
		return nil, liberr.Wrap(err)
	}

	hosts := map[string]*api.Host{}
	for i := range list.Items {
		host := &list.Items[i]
		if !libref.Equals(&host.Spec.Provider, &ctx.Plan.Spec.Provider.Source) {
			continue
		}
		if host.Spec.Secret.Namespace != host.Namespace || !host.Status.HasCondition(libcnd.Ready) {
			continue
		}
		ref := host.Spec.Ref
		m := &vsphere.Host{}
		if pErr := ctx.Source.Inventory.Find(m, ref); pErr != nil {
			if errors.As(pErr, &web.NotFoundError{}) {
				continue
			}
			return nil, liberr.Wrap(pErr)
		}
		// Ready can be stale (a cached status), so the binding is
		// re-verified against the current state before declaring credentials usable.
		secret := &core.Secret{}
		err = offload.LiveReader(ctx.Client).Get(context.TODO(), client.ObjectKey{
			Namespace: host.Spec.Secret.Namespace,
			Name:      host.Spec.Secret.Name,
		}, secret)
		if err != nil {
			if k8serr.IsNotFound(err) || k8serr.IsForbidden(err) {
				continue
			}
			return nil, liberr.Wrap(err)
		}
		if offload.ValidateHostLogin(host, ctx.Source.Provider, ctx.Map.Storage, secret) != nil || vsphere.CheckHostBinding(host, ctx.Source.Provider, secret, m) != nil {
			continue
		}
		hosts[m.ID] = host
	}

	return hosts, nil
}
