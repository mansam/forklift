package version

import (
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	libcnd "github.com/kubev2v/forklift/pkg/lib/condition"
)

// ValidApplianceImage reports whether the image is a pull spec with an explicit registry.
func ValidApplianceImage(image string) bool {
	host, _, found := strings.Cut(image, "/")
	if !found || (host != "localhost" && !strings.ContainsAny(host, ".:")) {
		return false
	}
	_, err := name.ParseReference(image)
	return err == nil
}

// VerificationDigest identifies the template artifact and appliance inputs tested by a probe.
// The private Secret is identified by its Provider namespace and published name, not its contents.
func VerificationDigest(cat *api.CopyApplianceTemplate, provider *api.Provider, image string) string {
	t := cat.Status.Template
	fields := []string{
		string(cat.UID), strconv.FormatInt(cat.Generation, 10), t.Moref, t.DiskHash, t.ConfigHash, t.BaseContainerImage,
		provider.Namespace, provider.Name, string(provider.UID), strconv.FormatInt(provider.Generation, 10),
		provider.Setting(api.CopyApplianceResourcePool), strconv.FormatBool(provider.CopyApplianceNbdSsl()),
		provider.Status.CopyApplianceSSHPrivateSecret, image,
	}
	if t.ImportedAt != nil {
		fields = append(fields, t.ImportedAt.UTC().Format(time.RFC3339Nano))
	}
	return hash(fields)
}

// CurrentVerification returns the recorded pass or failure reason if it matches the current inputs, or an empty string.
func CurrentVerification(cat *api.CopyApplianceTemplate, provider *api.Provider, image string) string {
	if !cat.DeletionTimestamp.IsZero() || cat.Status.ObservedGeneration != cat.Generation || cat.Status.Template.Moref == "" {
		return ""
	}
	if !provider.DeletionTimestamp.IsZero() || provider.Status.CopyApplianceSSHPrivateSecret == "" ||
		cat.Namespace != provider.Namespace || cat.Spec.Provider.Namespace != provider.Namespace || cat.Spec.Provider.Name != provider.Name {
		return ""
	}
	verdict := cat.Status.FindCondition(api.CopyApplianceChecked)
	if verdict == nil || verdict.Status != libcnd.True || len(verdict.Items) != 1 || !ValidApplianceImage(image) {
		return ""
	}
	if verdict.Items[0] != VerificationDigest(cat, provider, image) {
		return ""
	}
	switch verdict.Reason {
	case api.CopyApplianceCheckPassed, api.CopyApplianceCheckFailed:
		return verdict.Reason
	default:
		return ""
	}
}
