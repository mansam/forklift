package work

import (
	"context"
	"slices"
	"strconv"
	"strings"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/plan"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

// Scope selects a Plan's protected disks. Archival covers all its migrations.
type Scope struct {
	Namespace       string
	Plan, Migration types.UID
	VM              string
}

type disk struct {
	Record
	work *core.ConfigMap
}

func (r *Scope) list(ctx context.Context, c client.Reader) (disks []disk, err error) {
	if r.Namespace == "" || r.Plan == "" || (r.VM != "" && r.Migration == "") {
		return nil, liberr.New("missing protected offload work identity")
	}
	list := &core.ConfigMapList{}
	err = offload.LiveReader(c).List(ctx, list, client.InNamespace(r.Namespace))
	if err != nil {
		return nil, liberr.Wrap(err)
	}
	for i := range list.Items {
		cm := &list.Items[i]
		if !strings.HasPrefix(cm.Name, Prefix) {
			continue
		}
		record, parseErr := Parse(cm)
		if parseErr != nil {
			return nil, parseErr
		}
		if record.Plan.UID != r.Plan || r.Migration != "" && record.Migration.UID != r.Migration || r.VM != "" && record.Spec.VmId != r.VM {
			continue
		}
		disks = append(disks, disk{record, cm})
	}
	return
}

// ListRecords returns protected disk identities for one migration scope.
func (r *Scope) ListRecords(ctx context.Context, c client.Reader) (records []Record, err error) {
	disks, err := r.list(ctx, c)
	if err != nil {
		return
	}
	for i := range disks {
		records = append(records, disks[i].Record)
	}
	return
}

// Cancel requests cleanup by immutable identity. Only the populator deletes
// execution resources and acknowledges cleanup.
func (r *Scope) Cancel(ctx context.Context, c client.Client) (done bool, err error) {
	disks, err := r.list(ctx, c)
	if err != nil {
		return
	}
	done = true
	for i := range disks {
		cm := disks[i].work
		if cm.Annotations[AnnCleaned] == "true" {
			continue
		}
		done = false
		if cm.DeletionTimestamp != nil || cm.Annotations[AnnCancel] != "" || cm.Annotations[AnnResult] != "" {
			continue
		}
		if cm.Annotations == nil {
			cm.Annotations = map[string]string{}
		}
		cm.Annotations[AnnCancel] = "true"
		err = c.Update(ctx, cm)
		if err != nil {
			return false, liberr.Wrap(err)
		}
	}
	return
}

// Reflect applies private disk results to the Plan's transfer step. Return the
// handled task names so the generic PVC path cannot overwrite them.
func (r *Scope) Reflect(ctx context.Context, c client.Reader, step *plan.Step, pvcs []*core.PersistentVolumeClaim) (seenByTask map[string]bool, err error) {
	if r.VM == "" || r.Migration == "" {
		return nil, liberr.New("missing VM transfer identity")
	}
	disks, err := r.list(ctx, c)
	if err != nil {
		return
	}
	seenByTask = make(map[string]bool, len(disks))
	for i := range disks {
		d := &disks[i]
		task, found := step.FindTask(d.Spec.VmdkPath)
		if !found || seenByTask[d.Spec.VmdkPath] {
			return nil, liberr.New("offload work does not match the migration tasks")
		}
		seenByTask[task.Name] = true
		status := Status(d.work)
		if task.Annotations == nil {
			task.Annotations = map[string]string{}
		}
		for key, value := range map[string]string{
			"result": status.Result, "xcopyUsed": status.XcopyUsed, "copyDurationSeconds": status.CopyDurationSeconds,
			"storageVendor": status.StorageVendor, "cloneMethod": status.CloneMethod, "storageProtocol": status.StorageProtocol,
			"provisionedBytes": status.ProvisionedBytes, "allocatedBytes": status.AllocatedBytes,
		} {
			if value != "" {
				task.Annotations[key] = value
			}
		}
		percentage, _ := strconv.ParseInt(status.Progress, 10, 64)
		task.Progress.Completed = task.Progress.Total * max(0, min(99, percentage)) / 100
		switch d.work.Annotations[AnnResult] {
		case Succeeded:
			if d.work.Annotations[AnnCleaned] != "true" {
				continue
			}
			found := slices.ContainsFunc(pvcs, func(p *core.PersistentVolumeClaim) bool {
				return p.UID == d.TargetUID && p.Namespace == d.Target.Namespace && p.Name == d.Target.Name && p.DeletionTimestamp == nil && p.Status.Phase == core.ClaimBound && p.Spec.VolumeName != "" && p.Spec.VolumeName == d.work.Annotations[AnnPVName]
			})
			if !found {
				task.AddError("The original offload target is missing or no longer bound.")
				continue
			}
			task.Phase = api.StepCompleted
			task.Reason = "Transfer completed."
			task.Progress.Completed = task.Progress.Total
			task.MarkCompleted()
		case Failed:
			task.AddError("The protected vSphere copy failed. Ask the installation administrator to check the worker logs.")
		case Recovery:
			task.AddError("The protected vSphere copy requires administrator recovery. Verify the storage operation and volume ownership before retrying.")
		case Canceled:
			task.AddError("The protected vSphere copy was canceled.")
		}
	}
	return
}
