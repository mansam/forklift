package vsphere

import (
	"context"
	"encoding/base64"
	"net"
	"net/url"
	"reflect"
	"strconv"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
	model "github.com/kubev2v/forklift/pkg/controller/provider/web/vsphere"
	liberr "github.com/kubev2v/forklift/pkg/lib/error"
	"github.com/kubev2v/forklift/pkg/lib/util"
	libvsphere "github.com/kubev2v/forklift/pkg/lib/vsphere"
	"github.com/kubev2v/forklift/pkg/settings"
	"github.com/kubev2v/forklift/pkg/storage/resolver"
)

func (r *diskRegistrar) readCredential(key client.ObjectKey) (secret *core.Secret, err error) {
	secret = &core.Secret{}
	err = offload.LiveReader(r.Client).Get(context.TODO(), key, secret)
	if err != nil || secret.DeletionTimestamp != nil {
		return nil, liberr.New("unable to read active offload credential", "reference", key)
	}
	return
}

func (r *diskRegistrar) buildDiskCredentials(record *work.Record) (data map[string][]byte, err error) {
	endpoint, err := r.offloadEndpoint()
	if err != nil {
		return
	}
	provider, err := r.readCredential(record.ProviderSecret)
	if err != nil {
		return
	}
	if len(provider.Data["user"]) == 0 || len(provider.Data["password"]) == 0 {
		return nil, liberr.New("incomplete offload Provider login")
	}
	data = map[string][]byte{
		"GOVMOMI_HOSTNAME": []byte(endpoint),
		"GOVMOMI_USERNAME": provider.Data["user"],
		"GOVMOMI_PASSWORD": provider.Data["password"],
		"GOVMOMI_INSECURE": []byte(strconv.FormatBool(libvsphere.InsecureFromSecret(provider))),
	}
	if ca, found := util.GetCACert(provider); found {
		data["GOVMOMI_CA_CERT"] = ca
	}
	if record.RequiresLease() {
		data["ESXI_CLONE_METHOD"] = []byte(record.CloneMethod)
	}
	switch record.CloneMethod {
	case api.ESXiCloneMethodAPI:
		err = r.addHostLogin(record, data)
	case api.ESXiCloneMethodSSH:
		err = r.addSSHKeys(record, data)
	case api.ESXiCloneMethodVIB, "", string(resolver.DiskTypeRDM), string(resolver.DiskTypeVVol):
	default:
		return nil, liberr.New("unsupported ESXi clone method")
	}
	if err != nil {
		return nil, err
	}
	if record.ArraySecret == record.ProviderSecret {
		return nil, liberr.New("offload requires distinct Provider and array logins")
	}
	array, err := r.readCredential(record.ArraySecret)
	if err != nil {
		return
	}
	err = addArrayCredentials(data, array.Data, api.StorageVendorProduct(record.Spec.StorageVendorProduct))
	return
}

func addArrayCredentials(dst, src map[string][]byte, vendor api.StorageVendorProduct) (err error) {
	keys := []string{"STORAGE_SKIP_SSL_VERIFICATION", "STORAGE_HTTP_TIMEOUT_SECONDS"}
	switch vendor {
	case api.StorageVendorProductPureFlashArray:
		keys = append(keys, "PURE_CLUSTER_PREFIX", "STORAGE_TOKEN")
	case api.StorageVendorProductVantara:
		keys = append(keys, "STORAGE_CA_CERT", "HOSTGROUP_ID_LIST", "STORAGE_ID", "STORAGE_PORT", "COPY_SPEED")
	case api.StorageVendorProductOntap:
		keys = append(keys, "STORAGE_CA_CERT", "ONTAP_SVM")
	case api.StorageVendorProductPowerFlex:
		keys = append(keys, "POWERFLEX_SYSTEM_ID")
	case api.StorageVendorProductPowerMax:
		keys = append(keys, "POWERMAX_SYMMETRIX_ID", "POWERMAX_PORT_GROUP_NAME")
	case api.StorageVendorProductPowerStore, api.StorageVendorProductPrimera3Par, api.StorageVendorProductInfinibox, api.StorageVendorProductFlashSystem:
	default:
		return liberr.New("unsupported offload vendor")
	}
	for _, k := range keys {
		if len(src[k]) != 0 {
			dst[k] = src[k]
		}
	}
	dst["STORAGE_HOSTNAME"] = src["STORAGE_HOSTNAME"]
	if len(dst["STORAGE_HOSTNAME"]) == 0 {
		dst["STORAGE_HOSTNAME"] = src["management_address"]
	}
	if !validArrayEndpoint(string(dst["STORAGE_HOSTNAME"])) {
		return liberr.New("invalid approved storage endpoint")
	}
	if timeout := dst["STORAGE_HTTP_TIMEOUT_SECONDS"]; len(timeout) != 0 {
		n, parseErr := strconv.Atoi(string(timeout))
		if parseErr != nil || n < 0 {
			return liberr.New("invalid storage API timeout")
		}
	}
	if port := dst["STORAGE_PORT"]; len(port) != 0 {
		n, parseErr := strconv.ParseUint(string(port), 10, 16)
		if parseErr != nil || n == 0 {
			return liberr.New("invalid storage API port")
		}
	}
	if vendor == api.StorageVendorProductFlashSystem || len(dst["STORAGE_TOKEN"]) != 0 {
		return
	}
	dst["STORAGE_USERNAME"], dst["STORAGE_PASSWORD"] = src["STORAGE_USERNAME"], src["STORAGE_PASSWORD"]
	if len(dst["STORAGE_USERNAME"]) == 0 && len(dst["STORAGE_PASSWORD"]) == 0 {
		dst["STORAGE_USERNAME"], dst["STORAGE_PASSWORD"] = src["username"], src["password"]
	}
	if len(dst["STORAGE_USERNAME"]) == 0 || len(dst["STORAGE_PASSWORD"]) == 0 {
		return liberr.New("incomplete offload array login")
	}
	return
}

// An administrator controls Host enrollment in the installation namespace.
// A map alone cannot authorize a tenant-edited Host to use another login.
func (r *diskRegistrar) addHostLogin(record *work.Record, data map[string][]byte) (err error) {
	id := record.Spec.MigrationHost
	selected := r.hosts[id]
	if id == "" || selected == nil || selected.Namespace != settings.ControllerNamespace() || selected.Namespace != record.Source.Namespace {
		return liberr.New("API cloning requires a Ready Host enrolled in the installation namespace")
	}
	host := &api.Host{}
	err = offload.LiveReader(r.Client).Get(context.TODO(), client.ObjectKeyFromObject(selected), host)
	if err != nil {
		return liberr.Wrap(err)
	}
	provider := host.Spec.Provider
	if host.UID == "" || host.UID != selected.UID || host.DeletionTimestamp != nil || host.Generation != selected.Generation ||
		!reflect.DeepEqual(host.Spec, selected.Spec) || provider.Name != record.Source.Name || provider.Namespace != record.Source.Namespace ||
		(provider.UID != "" && provider.UID != record.Source.UID) || (host.Spec.Ref.ID != "" && host.Spec.Ref.ID != id) ||
		net.ParseIP(host.Spec.IpAddress) == nil || host.Spec.Secret.Namespace != host.Namespace {
		return liberr.New("offload Host enrollment changed")
	}
	record.Host = work.Ref(host)
	record.HostSecret = client.ObjectKey{Namespace: host.Spec.Secret.Namespace, Name: host.Spec.Secret.Name}
	if record.HostSecret == record.ArraySecret || record.HostSecret == record.ProviderSecret {
		return liberr.New("offload requires a dedicated Host login")
	}
	secret, err := r.readCredential(record.HostSecret)
	if err != nil {
		return
	}
	inventory, err := r.host(id)
	if err != nil {
		return
	}
	if inventory.ID != id || model.CheckHostBinding(host, r.Source.Provider, secret, inventory) != nil {
		return liberr.New("offload Host binding does not match the approved Provider and inventory")
	}
	if len(secret.Data["user"]) == 0 || len(secret.Data["password"]) == 0 {
		return liberr.New("incomplete offload Host login")
	}
	data["ESXI_HOST_ADDRESS"] = []byte(formatHostAddress(host.Spec.IpAddress))
	data["ESXI_HOST_USERNAME"] = secret.Data["user"]
	data["ESXI_HOST_PASSWORD"] = secret.Data["password"]
	data["ESXI_HOST_INSECURE_SKIP_VERIFY"] = []byte(strconv.FormatBool(libvsphere.InsecureFromSecret(secret)))
	if ca, found := util.GetCACert(secret); found {
		data["ESXI_HOST_CA_CERT"] = ca
	}
	return
}

func (r *diskRegistrar) addSSHKeys(record *work.Record, data map[string][]byte) (err error) {
	provider := record.Source
	if provider.Namespace != settings.ControllerNamespace() {
		return liberr.New("SSH cloning requires a Provider enrolled in the installation namespace")
	}
	private, err := util.GenerateSSHPrivateSecretName(provider.Name)
	if err != nil {
		return
	}
	public, err := util.GenerateSSHPublicSecretName(provider.Name)
	if err != nil {
		return
	}
	record.SSHPrivate = client.ObjectKey{Namespace: provider.Namespace, Name: private}
	record.SSHPublic = client.ObjectKey{Namespace: provider.Namespace, Name: public}
	for _, key := range []struct {
		ref        client.ObjectKey
		field, env string
	}{
		{record.SSHPrivate, "private-key", "SSH_PRIVATE_KEY"},
		{record.SSHPublic, "public-key", "SSH_PUBLIC_KEY"},
	} {
		secret, readErr := r.readCredential(key.ref)
		if readErr != nil {
			return readErr
		}
		owner := meta.GetControllerOf(secret)
		if owner == nil || owner.Kind != "Provider" || owner.APIVersion != api.SchemeGroupVersion.String() ||
			owner.UID != provider.UID || owner.Name != provider.Name || len(secret.Data[key.field]) == 0 {
			return liberr.New("missing SSH key or ownership by the approved Provider")
		}
		data[key.env] = []byte(base64.StdEncoding.EncodeToString(secret.Data[key.field]))
	}
	return
}

func (r *Builder) offloadEndpoint() (host string, err error) {
	u, err := url.Parse(r.Source.Provider.Spec.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "https" || u.RawQuery != "" || u.Fragment != "" {
		return "", liberr.New("invalid approved vSphere endpoint")
	}
	host = u.Host
	if u.Path != "" && u.Path != "/sdk" && u.Path != "/" {
		host += u.EscapedPath()
	}
	return
}

func validArrayEndpoint(address string) bool {
	u, err := url.Parse(resolver.EnsureScheme(address))
	return err == nil && u.User == nil && u.Hostname() != "" && u.Scheme == "https" && u.RawQuery == "" && u.Fragment == ""
}
