package provider

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"reflect"
	"time"

	v1 "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	k8sutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/nbd-container/announce"
)

// DeleteLegacyChecks removes diskless checks owned by the Provider rather than a CAT.
func (r *Reconciler) DeleteLegacyChecks(ctx context.Context, provider *api.Provider) (err error) {
	list := &api.CopyApplianceList{}
	err = r.List(ctx, list, client.InNamespace(provider.Namespace), client.MatchingLabels{
		api.LabelApp: api.AppForklift, api.LabelSubapp: api.SubappCheck, api.LabelProvider: string(provider.UID),
	})
	if err != nil {
		return liberr.Wrap(err)
	}
	for i := range list.Items {
		probe := &list.Items[i]
		owner := meta.GetControllerOfNoCopy(probe)
		if owner == nil || owner.UID != provider.UID || owner.Name != provider.Name ||
			owner.Kind != "Provider" || owner.APIVersion != api.SchemeGroupVersion.String() ||
			probe.Labels[api.LabelMigration] != "" || len(probe.Spec.AttachDisks) != 0 || !probe.DeletionTimestamp.IsZero() {
			continue
		}
		err = r.Delete(ctx, probe, client.Preconditions{UID: &probe.UID})
		if k8serr.IsNotFound(err) {
			err = nil
		}
		if err != nil {
			return liberr.Wrap(err)
		}
	}
	return
}

// copyApplianceTemplateSync keeps a provider's copy appliance template in step with the provider's
// settings and the controller's own image settings. The template itself is
// created by the console or the API; this only maintains one that is already
// there. Built for a single reconcile pass and discarded.
type copyApplianceTemplateSync struct {
	client   client.Client
	provider *api.Provider
}

func newCopyApplianceTemplateSync(client client.Client, provider *api.Provider) *copyApplianceTemplateSync {
	return &copyApplianceTemplateSync{client: client, provider: provider}
}

// Run applies the provider's settings to its copy appliance template.
func (s *copyApplianceTemplateSync) Run(ctx context.Context) error {
	if !inventoryReady(s.provider) {
		return nil
	}
	if Settings.BaseDiskContainerImage == "" {
		return nil
	}

	template := &api.CopyApplianceTemplate{}
	key := client.ObjectKey{
		Namespace: s.provider.Namespace,
		Name:      s.provider.CopyApplianceTemplateName(),
	}
	err := s.client.Get(ctx, key, template)
	if k8serr.IsNotFound(err) {
		// Created explicitly by the console or the API; not ours to make.
		return nil
	}
	if err != nil {
		return liberr.Wrap(err, "template", key.Name)
	}

	found := template.DeepCopy()
	// The template request owns placement; provider reconciliation updates build settings.
	template.Spec.Provider = v1.ObjectReference{
		Name:      s.provider.Name,
		Namespace: s.provider.Namespace,
	}
	template.Spec.TemplateName = s.provider.CopyApplianceTemplateName()
	template.Spec.BaseDisk = api.CopyApplianceTemplateBaseDisk{
		ContainerImage: Settings.BaseDiskContainerImage,
	}
	template.Spec.Resources = api.CopyApplianceTemplateResources{
		CPU:       Settings.TemplateCPU,
		MemoryMiB: Settings.TemplateMemoryMiB,
	}
	template.Spec.BuilderImage = Settings.BuilderImage

	if err = k8sutil.SetControllerReference(s.provider, template, s.client.Scheme()); err != nil {
		return liberr.Wrap(err)
	}
	if reflect.DeepEqual(found.Spec, template.Spec) &&
		reflect.DeepEqual(found.OwnerReferences, template.OwnerReferences) {
		return nil
	}
	// Update rather than Patch: a patch is sent even when the diff is empty,
	// which would turn every pass into a write.
	if err = s.client.Update(ctx, template); err != nil {
		return liberr.Wrap(err, "template", key.Name)
	}
	return nil
}

// Subject names of the issued certificates.
const (
	tlsCAName     = "forklift-copy-appliance-template-ca"
	tlsClientName = "forklift-controller"
)

// tlsLifetime is how long the issued certificates are good for. There is no
// renewal: the material is regenerated with the provider's SSH keys, and an
// appliance is a transient clone that outlives neither.
const tlsLifetime = 10 * 365 * 24 * time.Hour

// tlsClockSkew backdates NotBefore so that a verifier whose clock runs behind
// the controller's does not reject a freshly issued certificate.
const tlsClockSkew = time.Hour

// copyApplianceTemplateTLS issues the mutual-TLS material a copyApplianceTemplate appliance serves its
// exports with: a private CA (and key), a placeholder server leaf, and the
// client half the controller queries it with. The CA key is kept so setup can
// mint a per-appliance server leaf with the guest IP SAN.
func copyApplianceTemplateTLS() (data map[string][]byte, err error) {
	caKey, ca, caPEM, err := issueCertificate(nil, nil, tlsCAName)
	if err != nil {
		return
	}
	caKeyDER, err := x509.MarshalPKCS8PrivateKey(caKey)
	if err != nil {
		err = fmt.Errorf("failed to marshal CA key: %w", err)
		return
	}
	serverCertPEM, serverKeyPEM, err := issueLeaf(ca, caKey, announce.ServerName, x509.ExtKeyUsageServerAuth)
	if err != nil {
		return
	}
	clientCertPEM, clientKeyPEM, err := issueLeaf(ca, caKey, tlsClientName, x509.ExtKeyUsageClientAuth)
	if err != nil {
		return
	}
	data = map[string][]byte{
		announce.CACert:     caPEM,
		announce.CAKey:      pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: caKeyDER}),
		announce.ServerCert: serverCertPEM,
		announce.ServerKey:  serverKeyPEM,
		announce.ClientCert: clientCertPEM,
		announce.ClientKey:  clientKeyPEM,
	}
	return
}

// ensureCopyApplianceTemplateTLS fills in the TLS material an appliance secret is missing.
// All keys are regenerated together: a leaf and a CA from different runs do not
// chain, so replacing only what is absent would leave the secret unusable.
func (r *Reconciler) ensureCopyApplianceTemplateTLS(secret *v1.Secret) error {
	complete := true
	for _, key := range announce.SecretTLSKeys {
		if len(secret.Data[key]) == 0 {
			complete = false
			break
		}
	}
	if complete {
		return nil
	}

	r.Log.Info("Generating copyApplianceTemplate TLS material for existing secret", "secret", secret.Name)
	data, err := copyApplianceTemplateTLS()
	if err != nil {
		return err
	}
	if secret.Data == nil {
		secret.Data = make(map[string][]byte, len(data))
	}
	for key, value := range data {
		secret.Data[key] = value
	}
	err = r.Update(context.TODO(), secret)
	if err != nil {
		return fmt.Errorf("failed to update secret %s with copyApplianceTemplate TLS material: %w", secret.Name, err)
	}
	return nil
}

// issueLeaf signs an end-entity certificate against the CA and returns it with
// its key, both PEM encoded.
func issueLeaf(ca *x509.Certificate, caKey *ecdsa.PrivateKey, name string, eku x509.ExtKeyUsage) (certPEM, keyPEM []byte, err error) {
	key, _, certPEM, err := issueCertificate(ca, caKey, name, eku)
	if err != nil {
		return
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		err = fmt.Errorf("failed to marshal %s key: %w", name, err)
		return
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return
}

// issueCertificate signs a certificate, self-signing it as a CA when there is
// no parent. A leaf carries the name as a DNS SAN as well as in the subject,
// because that is the half a Go client verifies.
func issueCertificate(parent *x509.Certificate, parentKey *ecdsa.PrivateKey, name string, eku ...x509.ExtKeyUsage) (key *ecdsa.PrivateKey, cert *x509.Certificate, certPEM []byte, err error) {
	key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		err = fmt.Errorf("failed to generate %s key: %w", name, err)
		return
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		err = fmt.Errorf("failed to generate %s serial: %w", name, err)
		return
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-tlsClockSkew),
		NotAfter:              now.Add(tlsLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           eku,
		BasicConstraintsValid: true,
	}
	if parent == nil {
		template.IsCA = true
		template.KeyUsage |= x509.KeyUsageCertSign
	} else {
		template.DNSNames = []string{name}
	}

	signer, signerKey := template, key
	if parent != nil {
		signer, signerKey = parent, parentKey
	}
	der, err := x509.CreateCertificate(rand.Reader, template, signer, &key.PublicKey, signerKey)
	if err != nil {
		err = fmt.Errorf("failed to sign %s certificate: %w", name, err)
		return
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		err = fmt.Errorf("failed to parse %s certificate: %w", name, err)
		return
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return
}
