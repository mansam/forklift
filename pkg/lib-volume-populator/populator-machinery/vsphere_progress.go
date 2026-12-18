package populator_machinery

import (
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"

	core "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

var vibVersion = regexp.MustCompile(`^(unknown|[0-9]{1,6}([.][0-9]{1,6}){1,3})$`)

// Never propagate worker messages, unrecognized labels or metric-reported results.
func (r *VSphereController) progress(ctx context.Context, cm *core.ConfigMap, record *work.Record, body string) (err error) {
	if body == "" {
		return
	}
	status := work.Status(cm)
	status.StorageVendor = record.Spec.StorageVendorProduct
	status.CloneMethod = record.CloneMethod
	for line := range strings.SplitSeq(body, "\n") {
		name, rest, ok := strings.Cut(line, "{")
		if !ok || !strings.HasPrefix(name, "vsphere_xcopy_volume_populator_") {
			continue
		}
		labels, raw, ok := strings.Cut(rest, "} ")
		if !ok || extractLabel(labels, "owner_uid") != string(record.TargetUID) {
			continue
		}
		value, parseErr := strconv.ParseFloat(raw, 64)
		if parseErr != nil || math.IsInf(value, 0) || math.IsNaN(value) || value < 0 {
			continue
		}
		number := strconv.FormatFloat(value, 'g', -1, 64)
		switch name {
		case "vsphere_xcopy_volume_populator_progress":
			if value <= 100 {
				status.Progress = strconv.Itoa(min(int(value), 99))
			}
		case "vsphere_xcopy_volume_populator_xcopy_used":
			if value == 0 || value == 1 {
				status.XcopyUsed = number
			}
		case "vsphere_xcopy_volume_populator_vib_version":
			if version := extractLabel(labels, "version"); value == 1 && vibVersion.MatchString(version) {
				status.VibVersion = version
			}
		case "vsphere_xcopy_volume_populator_source_disk_bytes":
			switch extractLabel(labels, "type") {
			case "provisioned":
				status.ProvisionedBytes = number
			case "datastore_allocated":
				status.AllocatedBytes = number
			}
		case "vsphere_xcopy_volume_populator_copy_duration_seconds":
			status.CopyDurationSeconds = number
			switch protocol := extractLabel(labels, "storage_protocol"); protocol {
			case "n/a", "iscsi", "fc", "nvme", "nfs":
				status.StorageProtocol = protocol
			}
			switch method := extractLabel(labels, "clone_method"); method {
			case "vib", "api", "ssh", "vvol", "rdm", "nfs":
				status.CloneMethod = method
			}
		}
	}
	data, err := json.Marshal(status)
	if err != nil {
		return liberr.Wrap(err)
	}
	if cm.Annotations[work.AnnMetrics] != string(data) {
		cm.Annotations[work.AnnMetrics] = string(data)
		err = r.saveState(ctx, cm)
		if err != nil {
			return
		}
	}
	return r.report(ctx, cm, record)
}

func (r *VSphereController) report(ctx context.Context, cm *core.ConfigMap, record *work.Record) (err error) {
	status := work.Status(cm)
	if r.metrics != nil && status.Result != "" {
		r.metrics.recordMetrics(record.TargetUID, status.Result)
		if status.CopyDurationSeconds != "" {
			duration, _ := strconv.ParseFloat(status.CopyDurationSeconds, 64)
			provisioned, _ := strconv.ParseFloat(status.ProvisionedBytes, 64)
			allocated, _ := strconv.ParseFloat(status.AllocatedBytes, 64)
			r.metrics.recordCompletionFromScrape(record.TargetUID, status.Result, string(record.Migration.UID), string(record.TargetUID), status.StorageVendor, status.CloneMethod, status.XcopyUsed, status.StorageProtocol, duration, provisioned, allocated)
		}
	}
	source := &api.VSphereXcopyVolumePopulator{}
	err = r.Sources.Get(ctx, record.Target, source)
	if err != nil {
		return liberr.Wrap(client.IgnoreNotFound(err))
	}
	if record.ValidateDataSource(source) != nil || source.Status == status {
		return
	}
	base := source.DeepCopy()
	source.Status = status
	err = r.Sources.Patch(ctx, source, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	if err != nil {
		return liberr.New("could not report vSphere disk progress")
	}
	return
}
