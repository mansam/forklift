package copyappliance

import (
	"strings"
	"testing"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
)

func TestBuildCheck(t *testing.T) {
	withSettings(t, testSettings())
	provider := testProvider()
	builder := &Builder{Provider: provider, Inventory: testInventory()}

	cat := testCopyApplianceTemplate()
	cat.Namespace = provider.Namespace
	cat.UID = "a32905c9-6071-45d4-8700-2bdd58d0e07c"
	appliance, err := builder.Check(cat)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}

	// There is no source VM to take disks from, and the template's own root
	// vmdk is not something a check appliance serves.
	if len(appliance.Spec.AttachDisks) != 0 {
		t.Errorf("AttachDisks = %+v, want none", appliance.Spec.AttachDisks)
	}
	if appliance.Spec.Template != "/DC0/vm/templates/vcenter-copy-appliance-template" {
		t.Errorf("Template = %q, want the copy appliance template's inventory path", appliance.Spec.Template)
	}
	// The same placement a migration appliance gets, which is the point: the
	// check proves that placement works.
	if appliance.Spec.Folder != "/DC0/vm/templates" || appliance.Spec.Datastore != "templates" {
		t.Errorf("placement = (%q, %q), want the template's folder and datastore",
			appliance.Spec.Folder, appliance.Spec.Datastore)
	}
	if appliance.Spec.Secret.Name != "copy-appliance-ssh-keys-vcenter-private" {
		t.Errorf("Secret = %v, want the copyApplianceTemplate private secret", appliance.Spec.Secret)
	}

	if len(appliance.Name) > maxVMNameLength {
		t.Errorf("Name = %q, want at most %d characters", appliance.Name, maxVMNameLength)
	}
	if appliance.Labels[api.LabelCopyApplianceTemplateUID] != string(cat.UID) {
		t.Errorf("missing CAT UID label: %v", appliance.Labels)
	}
	if _, found := appliance.Labels[api.LabelVM]; found {
		t.Errorf("label %q is set, but a check appliance has no source VM", api.LabelVM)
	}
	if appliance.Labels[api.LabelSubapp] != api.SubappCheck {
		t.Errorf("label %q = %q, want %q",
			api.LabelSubapp, appliance.Labels[api.LabelSubapp], api.SubappCheck)
	}
	if appliance.Labels[api.LabelProvider] != string(provider.UID) {
		t.Errorf("label %q = %q, want the provider's UID",
			api.LabelProvider, appliance.Labels[api.LabelProvider])
	}
}

// Placement has nothing to work from without the template's moref, and a
// blank one would send the finder looking for "the default" object.
func TestBuildCheckRejectsAnUnimportedTemplate(t *testing.T) {
	withSettings(t, testSettings())
	copyApplianceTemplate := testCopyApplianceTemplate()
	copyApplianceTemplate.Status.Template.Moref = ""
	builder := &Builder{Provider: testProvider(), Inventory: testInventory()}

	_, err := builder.Check(copyApplianceTemplate)
	if err == nil {
		t.Fatal("Check succeeded without a template moref")
	}
	if !strings.Contains(err.Error(), "moref") {
		t.Errorf("error = %v, want it to name the missing moref", err)
	}
}
