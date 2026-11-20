package vsphere_test

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1/ref"
	"github.com/kubev2v/forklift/pkg/controller/copyappliancetemplate"
	vsphereCollector "github.com/kubev2v/forklift/pkg/controller/provider/container/vsphere"
	vspheremodel "github.com/kubev2v/forklift/pkg/controller/provider/model/vsphere"
	providerweb "github.com/kubev2v/forklift/pkg/controller/provider/web"
	"github.com/kubev2v/forklift/pkg/controller/provider/web/base"
	vsphereweb "github.com/kubev2v/forklift/pkg/controller/provider/web/vsphere"
	templatevsphere "github.com/kubev2v/forklift/pkg/copyappliancetemplate/vsphere"
	libcontainer "github.com/kubev2v/forklift/pkg/lib/inventory/container"
	libmodel "github.com/kubev2v/forklift/pkg/lib/inventory/model"
)

// The simulator harness below is duplicated from the collector package's
// scoped-datacenter tests: Go test files are not importable across packages.

// scopedVCenter starts a two-datacenter vCenter simulator. The collector's
// connect() logs into the vAPI REST endpoint of a vCenter, which the
// simulator does not serve, so just enough of it is served here: session
// login and an empty tag list.
func scopedVCenter(t *testing.T) (*simulator.Model, *simulator.Server) {
	t.Helper()
	sim := simulator.VPX()
	sim.Datacenter = 2
	err := sim.Create()
	if err != nil {
		t.Fatalf("create simulator model: %v", err)
	}
	t.Cleanup(sim.Remove)
	// NewServer creates the ServeMux if it is still nil; assign it here so
	// the REST handler is registered before the server accepts connections.
	if sim.Service.ServeMux == nil {
		sim.Service.ServeMux = http.NewServeMux()
	}
	sim.Service.ServeMux.HandleFunc("/rest/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/com/vmware/cis/session":
			_ = json.NewEncoder(w).Encode(map[string]string{"value": "scoped-client-test-session"})
		case "/rest/com/vmware/cis/tagging/tag":
			_ = json.NewEncoder(w).Encode(map[string][]string{"value": nil})
		default:
			http.NotFound(w, r)
		}
	})
	server := sim.Service.NewServer()
	t.Cleanup(server.Close)
	return sim, server
}

// scopedCollector builds a collector connected to the simulator with the
// given provider settings, and its own object database. The database is not
// closed by a cleanup: the container runs the collector's update loop as a
// goroutine that unwinds asynchronously after the container deletes it, and
// closing the database during that unwind races. The process is short-lived
// and the temp directory is reclaimed with the file open.
func scopedCollector(t *testing.T, server *simulator.Server, settings map[string]string) (*vsphereCollector.Collector, *api.Provider) {
	t.Helper()
	db := libmodel.New(filepath.Join(t.TempDir(), "inventory.db"), vspheremodel.All()...)
	err := db.Open(true)
	if err != nil {
		t.Fatalf("open inventory db: %v", err)
	}
	providerType := api.VSphere
	provider := &api.Provider{
		ObjectMeta: meta.ObjectMeta{
			Name:      "scoped-client-test",
			Namespace: "test",
			UID:       "scoped-client-test-uid",
		},
		Spec: api.ProviderSpec{
			Type:     &providerType,
			URL:      server.URL.String(),
			Settings: settings,
		},
	}
	password, _ := server.URL.User.Password()
	secret := &core.Secret{
		Data: map[string][]byte{
			"user":               []byte(server.URL.User.Username()),
			"password":           []byte(password),
			"insecureSkipVerify": []byte("true"),
		},
	}
	return vsphereCollector.New(db, provider, secret), provider
}

// TestScopedProviderInventory exercises VM lookup and template import through the provider inventory.
func TestScopedProviderInventory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sim, server := scopedVCenter(t)
	gc, err := govmomi.NewClient(t.Context(), server.URL, true)
	if err != nil {
		t.Fatal(err)
	}
	vc, err := templatevsphere.NewClient(gc)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = vc.Close(t.Context()) }()
	root, err := find.NewFinder(gc.Client).Folder(t.Context(), "/DC0/vm")
	if err != nil {
		t.Fatal(err)
	}
	folder, err := root.CreateFolder(t.Context(), "Appliances")
	if err != nil {
		t.Fatal(err)
	}
	collector, provider := scopedCollector(t, server, map[string]string{api.Datacenter: "DC0"})
	container := libcontainer.New()
	err = container.Add(collector)
	if err != nil {
		t.Fatalf("add the collector to the container: %v", err)
	}
	t.Cleanup(func() {
		container.Delete(provider)
		// The collector's update loop unwinds asynchronously after the
		// delete cancels it; wait for it here so its logout does not race
		// the simulator cleanup's server shutdown.
		deadline := time.Now().Add(30 * time.Second)
		for collector.HasParity() {
			if time.Now().After(deadline) {
				t.Log("collector still reports parity at cleanup; continuing anyway")
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	waitParity(t, collector)

	router := gin.New()
	for _, h := range vsphereweb.Handlers(container) {
		h.AddRoutes(router)
	}
	restServer := httptest.NewServer(router)
	t.Cleanup(restServer.Close)
	pointClientAt(t, restServer)
	writeKubeconfig(t)

	client, err := providerweb.NewClient(provider)
	if err != nil {
		t.Fatalf("build the inventory client: %v", err)
	}
	dc0VM := simulatorVM(t, sim, "DC0")
	dc1VM := simulatorVM(t, sim, "DC1")

	t.Run("template import uses the selected inventory objects", func(t *testing.T) {
		spec := api.CopyApplianceTemplateSpec{
			Datastore: "/DC0/datastore/LocalDS_0",
			Network:   "/DC0/network/VM Network",
			Folder:    "/DC0/vm",
		}
		builder := copyappliancetemplate.PlacementBuilder{Inventory: client, Client: gc.Client}
		placement, err := builder.Build(t.Context(), spec)
		if err != nil {
			t.Fatal(err)
		}
		if placement.FolderPath != spec.Folder || placement.Folder != root.Reference() || placement.Network.Type != "Network" {
			t.Fatalf("unexpected import placement: %+v", placement)
		}
		host := sim.Map().Get(placement.Host).(*simulator.HostSystem)
		if parent := simulatorParent(sim, &placement.Pool); parent == nil || *parent != *host.Parent {
			t.Fatalf("host %s and root pool %s belong to different compute resources", placement.Host, placement.Pool)
		}
		disk := filepath.Join(t.TempDir(), "appliance.vmdk")
		header := make([]byte, 512)
		binary.LittleEndian.PutUint32(header[:4], 0x564d444b)
		binary.LittleEndian.PutUint32(header[8:12], 1<<16)
		binary.LittleEndian.PutUint64(header[12:20], 2048)
		if err = os.WriteFile(disk, header, 0600); err != nil {
			t.Fatal(err)
		}
		imported, err := vc.ImportOVF(t.Context(), templatevsphere.ImportOptions{
			Name: "test-appliance", VMDKPath: disk, Placement: placement,
			TemplateDiskHash: "disk", TemplateConfigHash: "config",
		})
		if err != nil {
			t.Fatal(err)
		}
		found, err := vc.FindVM(t.Context(), placement.FolderPath, imported.Name, true)
		if err != nil || found.Moref != imported.Moref {
			t.Fatalf("lookup of imported template: %+v, %v", found, err)
		}
		var props mo.VirtualMachine
		if err = imported.VM.Properties(t.Context(), imported.VM.Reference(), []string{"config.template", "parent", "datastore", "network"}, &props); err != nil {
			t.Fatal(err)
		}
		if props.Config == nil || !props.Config.Template || props.Parent == nil || *props.Parent != placement.Folder {
			t.Fatal("imported object is not a template in the selected VM folder")
		}
		if len(props.Datastore) != 1 || props.Datastore[0] != placement.Datastore || len(props.Network) != 1 || props.Network[0] != placement.Network {
			t.Fatalf("import used datastore %v, network %v; placement %+v", props.Datastore, props.Network, placement)
		}
		spec.Folder = "/DC0/vm/Appliances"
		var networks []vsphereweb.Network
		if err = client.List(&networks, base.Param{Key: vsphereweb.DetailParam, Value: "all"}); err != nil {
			t.Fatal(err)
		}
		for _, network := range networks {
			if network.Variant == vspheremodel.NetDvPortGroup && strings.Contains(network.Name, "DVPG") {
				spec.Network = network.Path
				break
			}
		}
		placement, err = builder.Build(t.Context(), spec)
		if err != nil || placement.Folder != folder.Reference() || placement.Network.Type != "DistributedVirtualPortgroup" {
			t.Fatalf("explicit VM folder and distributed port group: %+v, %v", placement, err)
		}
		spec.Network = "/DC1/network/VM Network"
		if _, err = builder.Build(t.Context(), spec); err == nil {
			t.Fatal("accepted a network outside the provider inventory")
		}
	})

	t.Run("template placement requires a VM folder within the scoped datacenter", func(t *testing.T) {
		builder := copyappliancetemplate.PlacementBuilder{Inventory: client, Client: gc.Client}
		for _, path := range []string{"", "DC0/vm", "/DC1/vm", "/DC0/datastore"} {
			_, err := builder.Build(t.Context(), api.CopyApplianceTemplateSpec{
				Datastore: "/DC0/datastore/LocalDS_0",
				Network:   "/DC0/network/VM Network",
				Folder:    path,
			})
			if err == nil || !strings.Contains(err.Error(), "spec.folder") {
				t.Errorf("expected an invalid folder error for %q, got %v", path, err)
			}
		}
	})

	t.Run("a VM inside the scoped datacenter resolves", func(t *testing.T) {
		_, err = client.VM(&ref.Ref{ID: dc0VM.Self.Value})
		if err != nil {
			t.Fatalf("resolve the scoped VM by ID: %v", err)
		}
		_, err = client.VM(&ref.Ref{Name: dc0VM.Name})
		if err != nil {
			t.Fatalf("resolve the scoped VM by name: %v", err)
		}
	})

	t.Run("a VM reference outside the scoped datacenter is not found", func(t *testing.T) {
		_, err = client.VM(&ref.Ref{ID: dc1VM.Self.Value})
		expectNotFound(t, err)
		_, err = client.VM(&ref.Ref{Name: dc1VM.Name})
		expectNotFound(t, err)
	})

	t.Run("template import rejects hosts in maintenance mode", func(t *testing.T) {
		var hosts []vsphereweb.Host
		err := client.List(&hosts)
		if err != nil {
			t.Fatal(err)
		}
		if len(hosts) == 0 {
			t.Fatal("provider inventory has no hosts")
		}
		for _, h := range hosts {
			host := object.NewHostSystem(gc.Client, types.ManagedObjectReference{Type: "HostSystem", Value: h.ID})
			task, err := host.EnterMaintenanceMode(t.Context(), 0, false, nil)
			if err != nil {
				t.Fatalf("put host %s in maintenance mode: %v", h.ID, err)
			}
			err = task.Wait(t.Context())
			if err != nil {
				t.Fatalf("wait for host %s to enter maintenance mode: %v", h.ID, err)
			}
		}
		builder := copyappliancetemplate.PlacementBuilder{Inventory: client, Client: gc.Client}
		_, err = builder.Build(t.Context(), api.CopyApplianceTemplateSpec{
			Datastore: "/DC0/datastore/LocalDS_0",
			Network:   "/DC0/network/VM Network",
			Folder:    "/DC0/vm",
		})
		if err == nil || !strings.Contains(err.Error(), "No available import host") {
			t.Fatalf("expected no available import host, got %v", err)
		}
	})
}

// waitParity blocks until the collector reports inventory parity, failing
// the test on timeout.
func waitParity(t *testing.T, collector *vsphereCollector.Collector) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !collector.HasParity() {
		if time.Now().After(deadline) {
			t.Fatal("collector never reached inventory parity")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// simulatorVM returns a virtual machine whose parent chain reaches the named
// datacenter in the simulator.
func simulatorVM(t *testing.T, sim *simulator.Model, dcName string) *simulator.VirtualMachine {
	t.Helper()
	var dcRef types.ManagedObjectReference
	for _, e := range sim.Map().All("Datacenter") {
		if dc, cast := e.(*simulator.Datacenter); cast && dc.Name == dcName {
			dcRef = dc.Self
			break
		}
	}
	if dcRef.Value == "" {
		t.Fatalf("datacenter %q not found in the simulator", dcName)
	}
	for _, e := range sim.Map().All("VirtualMachine") {
		vm, cast := e.(*simulator.VirtualMachine)
		if !cast {
			continue
		}
		for parent := vm.Entity().Parent; parent != nil; parent = simulatorParent(sim, parent) {
			if *parent == dcRef {
				return vm
			}
		}
	}
	t.Fatalf("no virtual machine under datacenter %q", dcName)
	return nil
}

// simulatorParent returns the parent of a simulator entity, or nil at the
// root folder.
func simulatorParent(sim *simulator.Model, ref *types.ManagedObjectReference) *types.ManagedObjectReference {
	entity, cast := sim.Map().Get(*ref).(mo.Entity)
	if !cast {
		return nil
	}
	return entity.Entity().Parent
}

// pointClientAt redirects the inventory REST client at the test server and
// disables request authorization, restoring both when the test ends.
func pointClientAt(t *testing.T, srv *httptest.Server) {
	t.Helper()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("split the test server address: %v", err)
	}
	nPort, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("parse the test server port: %v", err)
	}
	s := base.Settings
	origScheme, origHost, origPort, origAuth :=
		s.Scheme, s.Host, s.Inventory.Port, s.AuthRequired
	s.Scheme = "http"
	s.Host = host
	s.Inventory.Port = nPort
	s.AuthRequired = false
	t.Cleanup(func() {
		s.Scheme = origScheme
		s.Host = origHost
		s.Inventory.Port = origPort
		s.AuthRequired = origAuth
	})
}

// writeKubeconfig writes a minimal kubeconfig and points KUBECONFIG at it:
// the REST client reads its authorization token through controller-runtime's
// kubeconfig, which must load before any request is sent.
func writeKubeconfig(t *testing.T) {
	t.Helper()
	const config = `apiVersion: v1
kind: Config
clusters:
- name: scoped-client-test
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: scoped-client-test
  context:
    cluster: scoped-client-test
    user: scoped-client-test
current-context: scoped-client-test
users:
- name: scoped-client-test
  user: {}
`
	path := filepath.Join(t.TempDir(), "kubeconfig")
	err := os.WriteFile(path, []byte(config), 0o600)
	if err != nil {
		t.Fatalf("write the kubeconfig: %v", err)
	}
	t.Setenv("KUBECONFIG", path)
}

// expectNotFound fails the test unless the error is the inventory client's
// not-found error.
func expectNotFound(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected the reference to not resolve")
	}
	var notFound providerweb.NotFoundError
	if !errors.As(err, &notFound) {
		t.Fatalf("expected a NotFoundError, got %v", err)
	}
}
