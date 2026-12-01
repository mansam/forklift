package copyappliancetemplate

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/ref"
	"github.com/kubev2v/forklift/pkg/controller/base"
	"github.com/kubev2v/forklift/pkg/copyappliancetemplate/version"
	"github.com/kubev2v/forklift/pkg/labeler"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/settings"
	"golang.org/x/crypto/ssh"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// Labels
const (
	LabelApp                    = "app"
	LabelSubapp                 = "subapp"
	LabelProvider               = "provider"
	LabelTemplateSecret         = "template-secret"
	AppForklift                 = "forklift"
	SubappCopyApplianceTemplate = "copy-appliance-template"
	SubappBuildPod              = "build-pod"
)

const (
	BuildContainer               = "build"
	QEMUGroup                    = 107
	QEMUUser                     = 107
	BaseDiskContainerImageVolume = "base-disk"
	WorkVolume                   = "work"
	SSHKeyVolume                 = "ssh-key"
	AuthorizedKey                = "authorized-key"
	PublicKey                    = "public-key"
	PublicKeyPath                = "public-key"
	PrivateKey                   = "private-key"
	CACert                       = "ca-cert.pem"
	CAKey                        = "ca-key.pem"
	ClientCert                   = "client-cert.pem"
	ClientKey                    = "client-key.pem"
	RSAPrivateKeyPreamble        = "RSA PRIVATE KEY"
	RSAPublicKeyPreamble         = "RSA PUBLIC KEY"
	CertificatePreamble          = "CERTIFICATE"
	ForkliftCASubjectName        = "forklift-copy-appliance-ca"
)

func NewSSHKeyPair() (kp SSHKeyPair, err error) {
	kp = SSHKeyPair{}
	kp.privateKey, err = rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	return
}

type SSHKeyPair struct {
	privateKey *rsa.PrivateKey
}

func (r *SSHKeyPair) AuthorizedKey() (key []byte, err error) {
	pk, err := ssh.NewPublicKey(&r.privateKey.PublicKey)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	key = ssh.MarshalAuthorizedKey(pk)
	return
}

func (r *SSHKeyPair) PrivateKeyPEM() []byte {
	privateKeyPEM := &pem.Block{
		Type:  RSAPrivateKeyPreamble,
		Bytes: x509.MarshalPKCS1PrivateKey(r.privateKey),
	}
	return pem.EncodeToMemory(privateKeyPEM)
}

func (r *SSHKeyPair) PublicKeyPEM() []byte {
	publicKeyPEM := &pem.Block{
		Type:  RSAPublicKeyPreamble,
		Bytes: x509.MarshalPKCS1PublicKey(&r.privateKey.PublicKey),
	}
	return pem.EncodeToMemory(publicKeyPEM)
}

func NewSelfSignedCA(commonName string) (selfsigned SelfSignedCA, err error) {
	selfsigned = SelfSignedCA{}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		err = liberr.Wrap(err)
		return
	}

	now := time.Now()
	skew := time.Hour
	lifetime := 10 * 365 * 24 * time.Hour
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             now.Add(-skew),
		NotAfter:              now.Add(lifetime),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	selfsigned.CACert, err = x509.ParseCertificate(der)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	selfsigned.CAKey = key
	return
}

type SelfSignedCA struct {
	CACert *x509.Certificate
	CAKey  *rsa.PrivateKey
}

func (r *SelfSignedCA) KeyPEM() []byte {
	privateKeyPEM := &pem.Block{
		Type:  RSAPrivateKeyPreamble,
		Bytes: x509.MarshalPKCS1PrivateKey(r.CAKey),
	}
	return pem.EncodeToMemory(privateKeyPEM)
}

func (r *SelfSignedCA) CertPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: CertificatePreamble, Bytes: r.CACert.Raw})
}

func (r *SelfSignedCA) Issue(name string, eku ...x509.ExtKeyUsage) (certificate SelfSignedCertificate, err error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	now := time.Now()
	skew := time.Hour
	lifetime := 10 * 365 * 24 * time.Hour
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		DNSNames:              []string{name},
		NotBefore:             now.Add(-skew),
		NotAfter:              now.Add(lifetime),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           eku,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, r.CACert, key.Public(), r.CAKey)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		err = liberr.Wrap(err)
		return
	}
	certificate.Cert = cert
	certificate.Key = key
	return
}

type SelfSignedCertificate struct {
	Cert *x509.Certificate
	Key  *rsa.PrivateKey
}

func (r *SelfSignedCertificate) KeyPEM() []byte {
	privateKeyPEM := &pem.Block{
		Type:  RSAPrivateKeyPreamble,
		Bytes: x509.MarshalPKCS1PrivateKey(r.Key),
	}
	return pem.EncodeToMemory(privateKeyPEM)
}

func (r *SelfSignedCertificate) CertPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: CertificatePreamble, Bytes: r.Cert.Raw})
}

type Labeler struct {
	labeler.Labeler
}

func (r *Labeler) CheckApplianceLabels(cat *api.CopyApplianceTemplate) map[string]string {
	return map[string]string{
		LabelApp:                       AppForklift,
		LabelSubapp:                    SubappCopyApplianceTemplate,
		api.LabelCopyApplianceTemplate: string(cat.UID),
	}
}

func (r *Labeler) TemplateLabels(provider *api.Provider) map[string]string {
	return map[string]string{
		LabelApp:      AppForklift,
		LabelSubapp:   SubappCopyApplianceTemplate,
		LabelProvider: string(provider.UID),
	}
}

func (r *Labeler) TemplateSecretLabels(cat *api.CopyApplianceTemplate) map[string]string {
	return map[string]string{
		LabelApp:                       AppForklift,
		LabelSubapp:                    SubappCopyApplianceTemplate,
		api.LabelCopyApplianceTemplate: string(cat.UID),
	}
}

func (r *Labeler) BuildPodSecretLabels(cat *api.CopyApplianceTemplate, templateSecret *core.Secret) map[string]string {
	labels := r.BuildPodLabels(cat)
	labels[LabelTemplateSecret] = string(templateSecret.UID)
	return labels
}

func (r *Labeler) BuildPodLabels(cat *api.CopyApplianceTemplate) map[string]string {
	return map[string]string{
		LabelApp:                       AppForklift,
		LabelSubapp:                    SubappBuildPod,
		api.LabelCopyApplianceTemplate: string(cat.UID),
	}
}

// Builder constructs objects for a copy appliance template build.
type Builder struct {
	CopyApplianceTemplate *api.CopyApplianceTemplate
	Labeler               Labeler
}

func (r *Builder) Template(provider *api.Provider) (cat *api.CopyApplianceTemplate) {
	cat = &api.CopyApplianceTemplate{
		ObjectMeta: meta.ObjectMeta{
			GenerateName: fmt.Sprintf("%s-", provider.Name),
			Labels:       r.Labeler.TemplateLabels(provider),
			Namespace:    provider.Namespace,
		},
		Spec: api.CopyApplianceTemplateSpec{
			TemplateName: fmt.Sprintf("forklift-%s-", provider.UID),
			Provider: core.ObjectReference{
				Namespace: provider.Namespace,
				Name:      provider.Name,
			},
			Datastore: ref.Ref{
				ID: provider.Setting(api.CopyApplianceDatastore),
			},
			Folder: ref.Ref{
				ID: provider.Setting(api.CopyApplianceFolder),
			},
			Network: ref.Ref{
				ID: provider.Setting(api.CopyApplianceNetwork),
			},
			Host: ref.Ref{
				ID: provider.Setting(api.CopyApplianceHost),
			},
			ResourcePool: ref.Ref{
				ID: provider.Setting(api.CopyApplianceResourcePool),
			},
			BaseDisk: api.CopyApplianceTemplateBaseDisk{
				ContainerImage: Settings.CopyApplianceTemplate.BaseDiskContainerImage,
			},
			Resources: api.CopyApplianceTemplateResources{
				CPU:       Settings.CopyApplianceTemplate.TemplateCPUs,
				MemoryMiB: Settings.CopyApplianceTemplate.TemplateMemoryMiB,
			},
		},
	}
	return
}

func (r *Builder) TemplateSecret(keys SSHKeyPair, certs SelfSignedCA) (secret *core.Secret) {
	authorizedKey, _ := keys.AuthorizedKey()
	cat := r.CopyApplianceTemplate
	secret = &core.Secret{
		ObjectMeta: meta.ObjectMeta{
			GenerateName: fmt.Sprintf("%s-", cat.Name),
			Namespace:    cat.Namespace,
			Labels:       r.Labeler.TemplateSecretLabels(cat),
		},
		Type: core.SecretTypeOpaque,
		StringData: map[string]string{
			AuthorizedKey: string(authorizedKey),
			PrivateKey:    string(keys.PrivateKeyPEM()),
			CACert:        string(certs.CertPEM()),
			CAKey:         string(certs.KeyPEM()),
		},
	}
	return
}

// CheckAppliance constructs the appliance used to check that the CopyApplianceTemplate
// built a working template.
func (r *Builder) CheckAppliance() (appliance *api.CopyAppliance) {
	cat := r.CopyApplianceTemplate
	appliance = &api.CopyAppliance{
		ObjectMeta: meta.ObjectMeta{
			GenerateName: fmt.Sprintf("%s-", cat.Name),
			Namespace:    cat.Namespace,
			Labels:       r.Labeler.CheckApplianceLabels(cat),
		},
		Spec: api.CopyApplianceSpec{
			CopyApplianceTemplate: core.ObjectReference{
				Namespace: cat.Namespace,
				Name:      cat.Name,
			},
			Datastore:    r.CopyApplianceTemplate.Status.Referenced.Datastore,
			Folder:       r.CopyApplianceTemplate.Status.Referenced.Folder,
			Host:         r.CopyApplianceTemplate.Status.Referenced.Host,
			ResourcePool: r.CopyApplianceTemplate.Status.Referenced.ResourcePool,
		},
	}
	return
}

// BuildPodSecret constructs the secret consumed by the build pod.
func (r *Builder) BuildPodSecret(templateSecret *core.Secret) *core.Secret {
	cat := r.CopyApplianceTemplate
	return &core.Secret{
		ObjectMeta: meta.ObjectMeta{
			GenerateName: fmt.Sprintf("%s-", cat.Name),
			Namespace:    cat.Namespace,
			Labels:       r.Labeler.BuildPodSecretLabels(cat, templateSecret),
		},
		Type: core.SecretTypeOpaque,
		StringData: map[string]string{
			settings.CopyApplianceTemplateFolderID:           cat.Status.Referenced.Folder.ID,
			settings.CopyApplianceTemplateDatastoreID:        cat.Status.Referenced.Datastore.ID,
			settings.CopyApplianceTemplateNetworkID:          cat.Status.Referenced.Network.ID,
			settings.CopyApplianceTemplateNetworkType:        cat.Status.Referenced.Network.Type,
			settings.CopyApplianceTemplateHostID:             cat.Status.Referenced.Host.ID,
			settings.CopyApplianceTemplateResourcePoolID:     cat.Status.Referenced.ResourcePool.ID,
			settings.VCenterURL:                              cat.Status.Referenced.Provider.Spec.URL,
			settings.VCenterUser:                             string(cat.Status.Referenced.ProviderSecret.Data["user"]),
			settings.VCenterPassword:                         string(cat.Status.Referenced.ProviderSecret.Data["password"]),
			settings.VCenterInsecure:                         fmt.Sprint(base.GetInsecureSkipVerifyFlag(cat.Status.Referenced.ProviderSecret)),
			settings.VCenterThumbprint:                       cat.Status.Referenced.Provider.Status.Fingerprint,
			settings.CopyApplianceTemplateBaseContainerImage: cat.Spec.BaseDisk.ContainerImage,
			PublicKey: string(templateSecret.Data[AuthorizedKey]),
		},
	}
}

// BuildPod constructs the pod that builds and uploads the template.
func (r *Builder) BuildPod(secret *core.Secret) *core.Pod {
	cat := r.CopyApplianceTemplate

	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			GenerateName: cat.Name + "-build-",
			Namespace:    cat.Namespace,
			Labels:       r.Labeler.BuildPodLabels(cat),
		},
		Spec: core.PodSpec{
			ActiveDeadlineSeconds: ptr.To(int64(7200)),
			RestartPolicy:         core.RestartPolicyNever,
			NodeSelector:          r.nodeSelector(),
			Volumes:               r.podVolumes(secret),
			Containers: []core.Container{
				{
					Name:            BuildContainer,
					Image:           r.containerImage(),
					SecurityContext: r.securityContext(),
					EnvFrom:         r.secretSource(secret),
					Env: []core.EnvVar{
						{Name: settings.CopyApplianceTemplateName, Value: cat.Spec.TemplateName},
						{Name: settings.CopyApplianceTemplateCPUs, Value: fmt.Sprint(r.cpuCount())},
						{Name: settings.CopyApplianceTemplateMemoryMiB, Value: fmt.Sprint(r.memoryMiB())},
						{Name: settings.CopyApplianceTemplateConfigHash, Value: version.ConfigHash(cat.Spec)},
						// FIXME(slucidi@redhat.com): this isn't parameterized so it doesn't really need to be configured here...
						{Name: "COPY_APPLIANCE_TEMPLATE_SSH_PUBLIC_KEY_FILE", Value: "/etc/copyApplianceTemplate/ssh/public-key"},
					},
					VolumeMounts: r.volumeMounts(),
					Resources: core.ResourceRequirements{
						Requests: core.ResourceList{
							core.ResourceCPU:    resource.MustParse(Settings.CopyApplianceTemplate.BuildPod.Resources.CPU.Request),
							core.ResourceMemory: resource.MustParse(Settings.CopyApplianceTemplate.BuildPod.Resources.Memory.Request),
							core.ResourceName("devices.kubevirt.io/kvm"): resource.MustParse("1"),
						},
						Limits: core.ResourceList{
							core.ResourceCPU:    resource.MustParse(Settings.CopyApplianceTemplate.BuildPod.Resources.CPU.Limit),
							core.ResourceMemory: resource.MustParse(Settings.CopyApplianceTemplate.BuildPod.Resources.Memory.Limit),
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

func (r *Builder) podVolumes(secret *core.Secret) (volumes []core.Volume) {
	workDir := core.EmptyDirVolumeSource{}
	sizeLimit := resource.MustParse(Settings.CopyApplianceTemplate.BuildPod.Resources.EmptyDir.Limit)
	if !sizeLimit.IsZero() {
		workDir.SizeLimit = &sizeLimit
	}
	volumes = []core.Volume{
		{
			Name:         WorkVolume,
			VolumeSource: core.VolumeSource{EmptyDir: &workDir},
		},
		{
			Name: BaseDiskContainerImageVolume,
			VolumeSource: core.VolumeSource{
				Image: &core.ImageVolumeSource{
					Reference:  r.CopyApplianceTemplate.Spec.BaseDisk.ContainerImage,
					PullPolicy: core.PullIfNotPresent,
				},
			},
		},
		{
			Name: SSHKeyVolume,
			VolumeSource: core.VolumeSource{
				Secret: &core.SecretVolumeSource{
					SecretName: secret.Name,
					Items: []core.KeyToPath{
						{Key: PublicKey, Path: PublicKeyPath},
					},
				},
			},
		},
	}
	return
}

func (r *Builder) volumeMounts() (mounts []core.VolumeMount) {
	mounts = []core.VolumeMount{
		{Name: WorkVolume, MountPath: "/work"},
		{Name: BaseDiskContainerImageVolume, MountPath: "/disk", ReadOnly: true},
		{Name: SSHKeyVolume, MountPath: "/etc/copyApplianceTemplate/ssh", ReadOnly: true},
	}
	return
}

func (r *Builder) secretSource(secret *core.Secret) (sources []core.EnvFromSource) {
	sources = []core.EnvFromSource{
		{
			SecretRef: &core.SecretEnvSource{
				LocalObjectReference: core.LocalObjectReference{
					Name: secret.Name,
				},
			},
		},
	}
	return
}

func (r *Builder) nodeSelector() map[string]string {
	nodeSelector := map[string]string{"node-role.kubernetes.io/worker": ""}
	for k, v := range r.CopyApplianceTemplate.Spec.NodeSelector {
		nodeSelector[k] = v
	}
	nodeSelector["kubevirt.io/schedulable"] = "true"
	return nodeSelector
}

// Same security model as virt-v2v conversion pods (non-root + unshare, KVM device).
func (r *Builder) securityContext() (sc *core.SecurityContext) {
	sc = &core.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities: &core.Capabilities{
			Drop: []core.Capability{"ALL"},
		},
		RunAsGroup:   ptr.To(int64(QEMUGroup)),
		RunAsUser:    ptr.To(int64(QEMUUser)),
		RunAsNonRoot: ptr.To(true),
	}
	seccompProfile := core.SeccompProfile{Type: core.SeccompProfileTypeRuntimeDefault}
	if Settings.OpenShift {
		unshare := "profiles/unshare.json"
		seccompProfile = core.SeccompProfile{
			Type:             core.SeccompProfileTypeLocalhost,
			LocalhostProfile: &unshare,
		}
	}
	sc.SeccompProfile = &seccompProfile
	return
}

func (r *Builder) containerImage() string {
	return Settings.CopyApplianceTemplate.BuildPod.Image
}

// // FIXME(slucidi@redhat.com): why are we calculating this differently here?
// TemplateHardware constructs the CPU and memory settings for vCenter.
//func (r *Builder) TemplateHardware() vimtypes.VirtualMachineConfigSpec {
//	return vimtypes.VirtualMachineConfigSpec{
//		NumCPUs:  int32(r.cpuCount()),
//		MemoryMB: int64(r.memoryMiB()),
//	}
//}

func (r *Builder) cpuCount() int {
	if r.CopyApplianceTemplate.Spec.Resources.CPU > 0 {
		return r.CopyApplianceTemplate.Spec.Resources.CPU
	}
	return Settings.CopyApplianceTemplate.TemplateCPUs
}

func (r *Builder) memoryMiB() int {
	if r.CopyApplianceTemplate.Spec.Resources.MemoryMiB > 0 {
		return r.CopyApplianceTemplate.Spec.Resources.MemoryMiB
	}
	return Settings.CopyApplianceTemplate.TemplateMemoryMiB
}
