package v1beta1

import (
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/ref"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const CopyApplianceTemplateFinalizer = "forklift/copy-appliance-template"

// LabelCopyApplianceTemplate marks build pods owned by a CopyApplianceTemplate (value is the
// template UID).
const LabelCopyApplianceTemplate = "forklift.konveyor.io/copy-appliance-template"

// LabelCopyApplianceTemplateUID identifies the template instance that owns a check appliance.
const LabelCopyApplianceTemplateUID = "forklift.konveyor.io/copy-appliance-template-uid"

// CopyApplianceTemplatePhase is the high-level lifecycle state of a CopyApplianceTemplate resource.
type CopyApplianceTemplatePhase string

const (
	CopyApplianceTemplatePhasePending   CopyApplianceTemplatePhase = "Pending"
	CopyApplianceTemplatePhaseRunning   CopyApplianceTemplatePhase = "Running"
	CopyApplianceTemplatePhaseSucceeded CopyApplianceTemplatePhase = "Succeeded"
	CopyApplianceTemplatePhaseFailed    CopyApplianceTemplatePhase = "Failed"
)

// CopyApplianceTemplateStage is the fine-grained pipeline position within the Running phase.
type CopyApplianceTemplateStage string

const (
	StageEnsureTemplate   CopyApplianceTemplateStage = "EnsureTemplate"
	StageBuildAndUpload   CopyApplianceTemplateStage = "BuildAndUpload"
	StageVerifyAppliance  CopyApplianceTemplateStage = "VerifyAppliance"
	StageTemplateFinished CopyApplianceTemplateStage = "Finished"
)

// Condition types set on CopyApplianceTemplate status.
const (
	CopyApplianceTemplateFailed   = "CopyApplianceTemplateFailed"
	CopyApplianceTemplateUpToDate = "TemplateUpToDate"
	CopyApplianceChecked          = "CopyApplianceChecked"
)

// Reasons for the CopyApplianceChecked condition.
const (
	CopyApplianceTemplateBuildPodFailed = "BuildPodFailed"
	CopyApplianceCheckPassed            = "CopyApplianceCheckPassed"
	CopyApplianceCheckFailed            = "CopyApplianceCheckFailed"
)

// CopyApplianceTemplateResources defines CPU and memory for the OVF descriptor.
type CopyApplianceTemplateResources struct {
	// +optional
	// +kubebuilder:default:=2
	CPU int `json:"cpu,omitempty"`
	// +optional
	// +kubebuilder:default:=4096
	MemoryMiB int `json:"memoryMiB,omitempty"`
}

// CopyApplianceTemplateBaseDisk configures the read-only containerdisk base image.
type CopyApplianceTemplateBaseDisk struct {
	// OCI image embedding the base qcow2 (KubeVirt containerdisk layout under /disk).
	// +optional
	ContainerImage string `json:"containerImage,omitempty"`
	// Optional dockerconfigjson secret for pulling containerImage.
	// +optional
	ImagePullSecret *core.LocalObjectReference `json:"imagePullSecret,omitempty"`
	// emptyDir size limit for the qcow2 overlay workspace. Unset means no limit.
	// +optional
	WorkGiB int64 `json:"workGiB,omitempty"`
}

// CopyApplianceTemplateSpec defines the desired state of CopyApplianceTemplate.
type CopyApplianceTemplateSpec struct {
	// Reference to a vSphere Provider.
	Provider core.ObjectReference `json:"provider" ref:"Provider"`
	// Base containerdisk image for overlay customization.
	// +optional
	BaseDisk CopyApplianceTemplateBaseDisk `json:"baseDisk,omitempty"`
	// vCenter template name after OVF import.
	// +optional
	TemplateName string `json:"templateName,omitempty"`
	// Canonical inventory path of the target datastore.
	// +kubebuilder:validation:Pattern=`^/[^/].*`
	Datastore ref.Ref `json:"datastore"`
	// Absolute vSphere VM inventory path, such as /Datacenter/vm or /Datacenter/vm/Migration.
	// +kubebuilder:validation:Pattern=`^/[^/].*`
	Folder ref.Ref `json:"folder"`
	// Canonical inventory path of the appliance port group.
	// +kubebuilder:validation:Pattern=`^/[^/].*`
	Network ref.Ref `json:"network"`
	//
	Host ref.Ref `json:"host"`
	//
	ResourcePool ref.Ref `json:"resourcePool"`
	// Multus NAD for the OVA build pod (same as Plan.spec.transferNetwork).
	// +optional
	TransferNetwork *core.ObjectReference `json:"transferNetwork,omitempty"`
	// Optional node selector for the build pod.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// OVF hardware descriptor overrides.
	// +optional
	Resources CopyApplianceTemplateResources `json:"resources,omitempty"`
	// Override for the copy appliance template builder container image.
	// Defaults to the controller COPY_APPLIANCE_TEMPLATE_BUILDER_IMAGE setting when empty.
	// +optional
	BuilderImage string `json:"builderImage,omitempty"`
}

// TemplateStatus tracks the vCenter template artifact.
type TemplateStatus struct {
	// Hash of the base containerdisk image.
	// +optional
	DiskHash string `json:"diskHash,omitempty"`
	// Hash of CPU/memory/network configuration.
	// +optional
	ConfigHash string `json:"configHash,omitempty"`
	// containerImage used for the base disk at build time.
	// +optional
	BaseContainerImage string `json:"baseContainerImage,omitempty"`
	// +optional
	ImportedAt *meta.Time `json:"importedAt,omitempty"`
	// vSphere managed object reference.
	// +optional
	Moref string `json:"moref,omitempty"`
}

// CopyApplianceTemplateStatus defines the observed state of CopyApplianceTemplate.
type CopyApplianceTemplateStatus struct {
	libcnd.Conditions `json:",inline"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +optional
	// +kubebuilder:validation:Enum=Pending;Running;Succeeded;Failed
	Phase CopyApplianceTemplatePhase `json:"phase,omitempty"`
	// +optional
	Stage CopyApplianceTemplateStage `json:"stage,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// Reference to the build pod when a template was successfully created.
	// +optional
	BuildPod *core.ObjectReference `json:"buildPod,omitempty"`
	// +optional
	Template TemplateStatus `json:"template,omitempty"`
	// +optional
	CompletionTime *meta.Time `json:"completionTime,omitempty"`
	// Referenced contains dependencies resolved during validation and is not persisted.
	Referenced CopyApplianceTemplateReferenced `json:"-"`
}

// CopyApplianceTemplateReferenced contains the resolved inputs for deployment.
type CopyApplianceTemplateReferenced struct {
	Provider       *Provider
	ProviderSecret *core.Secret
	Folder         ref.Ref
	Datastore      ref.Ref
	Network        ref.Ref
	Host           ref.Ref
	ResourcePool   ref.Ref
}

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +k8s:openapi-gen=true
// +kubebuilder:resource:shortName=catpl
// +kubebuilder:printcolumn:name="PHASE",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="STAGE",type=string,JSONPath=".status.stage"
// +kubebuilder:printcolumn:name="READY",type=string,JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:subresource:status
type CopyApplianceTemplate struct {
	meta.TypeMeta   `json:",inline"`
	meta.ObjectMeta `json:"metadata,omitempty"`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
	Spec   CopyApplianceTemplateSpec   `json:"spec"`
	Status CopyApplianceTemplateStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type CopyApplianceTemplateList struct {
	meta.TypeMeta `json:",inline"`
	meta.ListMeta `json:"metadata,omitempty"`
	Items         []CopyApplianceTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(&CopyApplianceTemplate{}, &CopyApplianceTemplateList{})
}
