package copyappliancetemplate

import (
	"fmt"

	vimtypes "github.com/vmware/govmomi/vim25/types"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/base"
	"github.com/kubev2v/forklift/pkg/copyappliancetemplate/version"
	templatevsphere "github.com/kubev2v/forklift/pkg/copyappliancetemplate/vsphere"
	"github.com/kubev2v/forklift/pkg/settings"
)

// Builder constructs objects for a copy appliance template build.
type Builder struct {
	Template *api.CopyApplianceTemplate
}

// CredentialsSecret constructs the secret consumed by the build pod.
func (b *Builder) CredentialsSecret(provider *api.Provider, credentials *core.Secret, placement templatevsphere.Placement) *core.Secret {
	cat := b.Template
	return &core.Secret{
		ObjectMeta: meta.ObjectMeta{
			Name:      cat.Name + credsSecretSuffix,
			Namespace: cat.Namespace,
		},
		Type: core.SecretTypeOpaque,
		StringData: map[string]string{
			settings.CopyApplianceTemplateFolderID:           placement.Folder.Value,
			settings.CopyApplianceTemplateDatastoreID:        placement.Datastore.Value,
			settings.CopyApplianceTemplateNetworkID:          placement.Network.Value,
			settings.CopyApplianceTemplateNetworkType:        placement.Network.Type,
			settings.CopyApplianceTemplateHostID:             placement.Host.Value,
			settings.CopyApplianceTemplateResourcePoolID:     placement.Pool.Value,
			settings.VCenterURL:                              provider.Spec.URL,
			settings.VCenterUser:                             string(credentials.Data["user"]),
			settings.VCenterPassword:                         string(credentials.Data["password"]),
			settings.VCenterInsecure:                         fmt.Sprint(base.GetInsecureSkipVerifyFlag(credentials)),
			settings.VCenterThumbprint:                       provider.Status.Fingerprint,
			settings.CopyApplianceTemplateContentHash:        cat.Status.Template.DiskHash,
			settings.CopyApplianceTemplateBaseContainerImage: cat.Spec.BaseDisk.ContainerImage,
		},
	}
}

// Pod constructs the pod that builds and uploads the template.
func (b *Builder) Pod(localSSHSecret string, annotations map[string]string) *core.Pod {
	cat := b.Template
	builderImage := Settings.BuilderImage
	if cat.Spec.BuilderImage != "" {
		builderImage = cat.Spec.BuilderImage
	}
	activeDeadline := int64(7200)
	nodeSelector := map[string]string{"node-role.kubernetes.io/worker": ""}
	for k, v := range cat.Spec.NodeSelector {
		nodeSelector[k] = v
	}
	nodeSelector["kubevirt.io/schedulable"] = "true"

	workDir := core.EmptyDirVolumeSource{}
	if giB := cat.Spec.BaseDisk.WorkGiB; giB > 0 {
		workDir.SizeLimit = resource.NewQuantity(giB*1024*1024*1024, resource.BinarySI)
	}

	nonRoot := true
	allowPrivilegeEscalation := false
	user, fsGroup := qemuUser, qemuGroup
	seccompProfile := core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault}
	if settings.Settings.OpenShift {
		unshare := "profiles/unshare.json"
		seccompProfile = core.SeccompProfile{
			Type:             core.SeccompProfileTypeLocalhost,
			LocalhostProfile: &unshare,
		}
	}

	// Same security model as virt-v2v conversion pods (non-root + unshare, KVM device).
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			GenerateName: cat.Name + "-build-",
			Namespace:    cat.Namespace,
			Annotations:  annotations,
			Labels: map[string]string{
				api.LabelCopyApplianceTemplate: cat.Name,
			},
		},
		Spec: core.PodSpec{
			RestartPolicy:         core.RestartPolicyNever,
			NodeSelector:          nodeSelector,
			ActiveDeadlineSeconds: &activeDeadline,
			SecurityContext: &core.PodSecurityContext{
				FSGroup:        &fsGroup,
				RunAsUser:      &user,
				RunAsNonRoot:   &nonRoot,
				SeccompProfile: &seccompProfile,
			},
			Volumes: []core.Volume{
				{
					Name: "base-disk",
					VolumeSource: core.VolumeSource{
						Image: &core.ImageVolumeSource{
							Reference:  cat.Spec.BaseDisk.ContainerImage,
							PullPolicy: core.PullIfNotPresent,
						},
					},
				},
				{
					Name:         "work",
					VolumeSource: core.VolumeSource{EmptyDir: &workDir},
				},
				{
					Name: "ssh-public-key",
					VolumeSource: core.VolumeSource{
						Secret: &core.SecretVolumeSource{
							SecretName: localSSHSecret,
							Items: []core.KeyToPath{
								{Key: "public-key", Path: "public-key"},
							},
						},
					},
				},
			},
			Containers: []core.Container{
				{
					Name:            "build",
					Image:           builderImage,
					ImagePullPolicy: core.PullAlways,
					SecurityContext: &core.SecurityContext{
						AllowPrivilegeEscalation: &allowPrivilegeEscalation,
						Capabilities:             &core.Capabilities{Drop: []core.Capability{"ALL"}},
					},
					EnvFrom: []core.EnvFromSource{{SecretRef: &core.SecretEnvSource{
						LocalObjectReference: core.LocalObjectReference{Name: cat.Name + credsSecretSuffix},
					}}},
					Env: []core.EnvVar{
						{Name: settings.CopyApplianceTemplateName, Value: cat.Spec.TemplateName},
						{Name: settings.CopyApplianceTemplateBuildPodCPUs, Value: fmt.Sprint(b.cpuCount())},
						{Name: settings.CopyApplianceTemplateBuildPodMemoryMiB, Value: fmt.Sprint(b.memoryMiB())},
						{Name: settings.CopyApplianceTemplateConfigHash, Value: version.ConfigHash(cat.Spec)},
						{Name: "COPY_APPLIANCE_TEMPLATE_SSH_PUBLIC_KEY_FILE", Value: "/etc/copyApplianceTemplate/ssh/public-key"},
					},
					VolumeMounts: []core.VolumeMount{
						{Name: "base-disk", MountPath: "/disk", ReadOnly: true},
						{Name: "work", MountPath: "/work"},
						{Name: "ssh-public-key", MountPath: "/etc/copyApplianceTemplate/ssh", ReadOnly: true},
					},
					Resources: core.ResourceRequirements{
						Requests: core.ResourceList{
							core.ResourceCPU:    resource.MustParse("500m"),
							core.ResourceMemory: resource.MustParse("2Gi"),
							core.ResourceName("devices.kubevirt.io/kvm"): resource.MustParse("1"),
						},
						Limits: core.ResourceList{
							core.ResourceCPU:    resource.MustParse("4"),
							core.ResourceMemory: resource.MustParse("8Gi"),
							core.ResourceName("devices.kubevirt.io/kvm"): resource.MustParse("1"),
						},
					},
				},
			},
		},
	}
	if cat.Spec.BaseDisk.ImagePullSecret != nil {
		pod.Spec.ImagePullSecrets = []core.LocalObjectReference{*cat.Spec.BaseDisk.ImagePullSecret}
	}
	return pod
}

// TemplateHardware constructs the CPU and memory settings for vCenter.
func (b *Builder) TemplateHardware() vimtypes.VirtualMachineConfigSpec {
	return vimtypes.VirtualMachineConfigSpec{
		NumCPUs:  b.cpuCount(),
		MemoryMB: int64(b.memoryMiB()),
	}
}

func (b *Builder) cpuCount() int32 {
	if b.Template.Spec.Resources.CPU > 0 {
		return b.Template.Spec.Resources.CPU
	}
	return version.DefaultCPU
}

func (b *Builder) memoryMiB() int32 {
	if b.Template.Spec.Resources.MemoryMiB > 0 {
		return b.Template.Spec.Resources.MemoryMiB
	}
	return version.DefaultMemoryMiB
}
