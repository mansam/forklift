package main_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/populator"
	populator_mocks "github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/populator/mocks"
	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/version"
	"github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/vmware"
	vmware_mocks "github.com/kubev2v/forklift/cmd/vsphere-copy-offload-populator/internal/vmware/mocks"
	"github.com/vmware/govmomi/cli/esx"
	"github.com/vmware/govmomi/object"
	"github.com/vmware/govmomi/vim25/types"
	"go.uber.org/mock/gomock"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestPopulator(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Populator Suite")
}

var _ = Describe("Populator", func() {
	var (
		mockCtrl      *gomock.Controller
		vmwareClient  *vmware_mocks.MockClient
		storageClient *populator_mocks.MockStorageApi
		underTest     populator.RemoteEsxcliPopulator
		hostLocker    populator.Hostlocker
		dummyHost     *object.HostSystem
	)

	vibVersionCmd := []string{"vmkfstools", "version"}
	vibVersionOK := func() {
		vmwareClient.EXPECT().RunEsxCommand(gomock.Any(), gomock.Any(), gomock.Eq(vibVersionCmd)).
			Return([]esx.Values{{"message": {fmt.Sprintf(`{"version": "%s"}`, version.VibVersion)}}}, nil)
	}

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		vmwareClient = vmware_mocks.NewMockClient(mockCtrl)
		storageClient = populator_mocks.NewMockStorageApi(mockCtrl)
		hostLocker = populator_mocks.NewMockHostlocker(mockCtrl)
		underTest = populator.RemoteEsxcliPopulator{
			VSphereClient: vmwareClient,
			StorageApi:    storageClient,
		}
		dummyHost = &object.HostSystem{
			Common: object.NewCommon(nil, types.ManagedObjectReference{Type: "HostSystem", Value: "host-1000"}),
		}
	})

	AfterEach(func() {
		mockCtrl.Finish()
	})

	type testCase struct {
		setup         func()
		sourceVmId    string
		sourceVMDK    string
		targetPVC     string
		migrationHost string
		want          error
	}

	DescribeTable("should handle various population scenarios",
		func(tc testCase) {
			progressCh := make(chan uint64)
			xcopyUsedCh := make(chan int)
			quitCh := make(chan error, 1)

			tc.setup()
			data := fmt.Sprintf(`{"name":"%s","volumeHandle":"disk-1"}`, tc.targetPVC)
			volume, err := populator.ParseTargetVolume(base64.StdEncoding.EncodeToString([]byte(data)))
			Expect(err).NotTo(HaveOccurred())

			// Drain channels to prevent blocking
			go func() {
				for range progressCh {
				}
			}()
			go func() {
				for range xcopyUsedCh {

				}
			}()

			go func() {
				defer GinkgoRecover()
				underTest.Populate(context.Background(), tc.sourceVmId, tc.migrationHost, tc.sourceVMDK, volume, hostLocker, progressCh, xcopyUsedCh, quitCh)
			}()

			if tc.want != nil {
				if tc.want.Error() == "" {
					Eventually(quitCh, "20s").Should(Receive(HaveOccurred()))
				} else {
					var receivedErr error
					Eventually(quitCh, "20s").Should(Receive(&receivedErr))
					Expect(receivedErr.Error()).To(Equal(tc.want.Error()))
				}
			} else {
				Eventually(quitCh, "20s").Should(Receive(BeNil()))
			}
		},
		Entry("non valid vmdkPath source", testCase{
			sourceVmId: "nonvalid.vmdk",
			sourceVMDK: "nonvalid.vmdk",
			targetPVC:  "pvc-12345",
			setup:      func() {},
			want:       fmt.Errorf(`Invalid vmdkPath "nonvalid.vmdk", should be '[datastore] vmname/xyz.vmdk'`),
		}),
		Entry("fail resolution of the volumeHandle targetPVC", testCase{
			sourceVmId: "my-vm",
			sourceVMDK: "[my-ds] my-vm/vmdisk.vmdk",
			targetPVC:  "pvc-12345",
			setup: func() {
				vmwareClient.EXPECT().GetEsxByVm(gomock.Any(), gomock.Any()).Return(dummyHost, nil)
				vibVersionOK()
				vmwareClient.EXPECT().GetDatastoreActiveAdapters(context.Background(), gomock.Any(), "my-ds", false).Return([]vmware.HostAdapter{{Name: "vmhb64", Id: "iqn.foobar"}}, nil)

				storageClient.EXPECT().EnsureClonnerIgroup(gomock.Any(), gomock.Any()).Return(nil, nil)
				storageClient.EXPECT().ResolvePVToLUN(populator.PersistentVolume{Name: "pvc-12345", VolumeHandle: "disk-1"}).Return(populator.LUN{}, fmt.Errorf("some error")).Times(1)
			},
			want: fmt.Errorf("some error"),
		}),
		Entry("fail get current mapping of targetPVC", testCase{
			sourceVmId: "my-vm",
			sourceVMDK: "[my-ds] my-vm/vmdisk.vmdk",
			targetPVC:  "pvc-12345",
			setup: func() {
				vmwareClient.EXPECT().GetEsxByVm(gomock.Any(), gomock.Any()).Return(dummyHost, nil)
				vibVersionOK()
				vmwareClient.EXPECT().GetDatastoreActiveAdapters(context.Background(), gomock.Any(), "my-ds", false).Return([]vmware.HostAdapter{{Name: "vmhb64", Id: "iqn.foobar"}}, nil)

				storageClient.EXPECT().EnsureClonnerIgroup(gomock.Any(), gomock.Any()).Return(nil, nil)
				storageClient.EXPECT().ResolvePVToLUN(populator.PersistentVolume{Name: "pvc-12345", VolumeHandle: "disk-1"}).Return(populator.LUN{NAA: "616263"}, nil)
				storageClient.EXPECT().CurrentMappedGroups(populator.LUN{NAA: "616263"}, nil).Return(nil, fmt.Errorf("some error"))
			},
			want: fmt.Errorf("failed to fetch the current initiator groups of the lun : some error"),
		}),
		Entry("fail to locate an ESX", testCase{
			sourceVmId: "my-vm",
			sourceVMDK: "[my-ds] my-vm/vmdisk.vmdk",
			targetPVC:  "pvc-12345",
			setup: func() {
				vmwareClient.EXPECT().GetEsxByVm(gomock.Any(), "my-vm").Return(nil, fmt.Errorf("no host found")).Times(1)
				vmwareClient.EXPECT().GetEsxById(gomock.Any(), gomock.Any()).Times(0)
			},
			want: fmt.Errorf("no host found"),
		}),
		Entry("migrationHost - fail to locate an ESX by id", testCase{
			sourceVmId:    "my-vm",
			migrationHost: "host-123",
			sourceVMDK:    "[my-ds] my-vm/vmdisk.vmdk",
			targetPVC:     "pvc-12345",
			setup: func() {
				vmwareClient.EXPECT().GetEsxById(gomock.Any(), "host-123").Return(nil, fmt.Errorf("no host found")).Times(1)
				vmwareClient.EXPECT().GetEsxByVm(gomock.Any(), gomock.Any()).Times(0)
			},
			want: fmt.Errorf("no host found"),
		}),
		Entry("SSH method skips VIB version check", testCase{
			sourceVmId: "my-vm",
			sourceVMDK: "[my-ds] my-vm/vmdisk.vmdk",
			targetPVC:  "pvc-12345",
			setup: func() {
				underTest.UseSSHMethod = true
				underTest.SSHPrivateKey = []byte("fake-key")
				underTest.SSHPublicKey = []byte("fake-pub")
				vmwareClient.EXPECT().GetEsxByVm(gomock.Any(), gomock.Any()).Return(dummyHost, nil)
				vmwareClient.EXPECT().RunEsxCommand(gomock.Any(), gomock.Any(), gomock.Eq(vibVersionCmd)).Times(0)
				vmwareClient.EXPECT().GetDatastoreActiveAdapters(context.Background(), gomock.Any(), "my-ds", false).Return([]vmware.HostAdapter{{Name: "vmhb64", Id: "iqn.foobar"}}, nil)
				storageClient.EXPECT().EnsureClonnerIgroup(gomock.Any(), gomock.Any()).Return(nil, nil)
				storageClient.EXPECT().ResolvePVToLUN(populator.PersistentVolume{Name: "pvc-12345", VolumeHandle: "disk-1"}).Return(populator.LUN{}, fmt.Errorf("some error")).Times(1)
			},
			want: fmt.Errorf("some error"),
		}),
		Entry("block copy succeeds with only lease access", testCase{
			sourceVmId: "my-vm",
			sourceVMDK: "[my-ds] my-vm/vmdisk.vmdk",
			targetPVC:  "pvc-12345",
			setup: func() {
				vmwareClient.EXPECT().GetEsxByVm(gomock.Any(), gomock.Any()).Return(dummyHost, nil)
				vibVersionOK()
				vmwareClient.EXPECT().GetDatastoreActiveAdapters(context.Background(), gomock.Any(), "my-ds", false).Return([]vmware.HostAdapter{{Name: "vmhbatest", Id: "iqn.foobar"}}, nil)

				storageClient.EXPECT().EnsureClonnerIgroup(gomock.Any(), gomock.Any()).Return(nil, nil)
				storageClient.EXPECT().ResolvePVToLUN(populator.PersistentVolume{Name: "pvc-12345", VolumeHandle: "disk-1"}).Return(populator.LUN{NAA: "naa.616263"}, nil)
				storageClient.EXPECT().CurrentMappedGroups(gomock.Any(), gomock.Any()).Return([]string{}, nil)
				storageClient.EXPECT().MapTarget(gomock.Any(), nil).Return(populator.LUN{NAA: "naa.616263"}, nil)
				// The real lease guard performs the rescan before copying.
				vmwareClient.EXPECT().RunEsxCommand(gomock.Any(), gomock.Any(), []string{"storage", "core", "device", "list", "-d", "naa.616263"}).Return([]esx.Values{{"Status": {"on"}}}, nil).Times(1)
				vmwareClient.EXPECT().RunEsxCommand(gomock.Any(), gomock.Any(),
					[]string{"vmkfstools", "clone", "-s", "/vmfs/volumes/my-ds/my-vm/vmdisk.vmdk", "-t", "/vmfs/devices/disks/naa.616263"}).
					Return([]esx.Values{{"message": {`{"taskId": "1"}`}}}, nil)
				vmwareClient.EXPECT().RunEsxCommand(gomock.Any(), gomock.Any(), []string{"vmkfstools", "taskGet", "-i", "1"}).
					Return([]esx.Values{{"message": {`{"exitCode": "0"}`}}}, nil).Times(2)
				vmwareClient.EXPECT().RunEsxCommand(gomock.Any(), gomock.Any(), []string{"vmkfstools", "taskClean", "-i", "1"}).
					Return([]esx.Values{{"message": {`{"exitCode": "0"}`}}}, nil)
				vmwareClient.EXPECT().RunEsxCommand(gomock.Any(), gomock.Any(), []string{"storage", "core", "device", "set", "--state", "off", "-d", "naa.616263"}).Return(nil, nil)
				vmwareClient.EXPECT().RunEsxCommand(gomock.Any(), gomock.Any(), []string{"storage", "core", "device", "list", "-d", "naa.616263"}).Return([]esx.Values{map[string][]string{"Status": {"off"}}}, nil).AnyTimes()
				vmwareClient.EXPECT().RunEsxCommand(gomock.Any(), gomock.Any(), []string{"storage", "core", "device", "detached", "remove", "-d", "naa.616263"}).Return(nil, nil)
				vmwareClient.EXPECT().RunEsxCommand(gomock.Any(), gomock.Any(), []string{"storage", "core", "adapter", "rescan", "-t", "delete", "-A", "vmhbatest"}).Return(nil, nil)
				storageClient.EXPECT().UnmapTarget(gomock.Any(), gomock.Any()).Return(nil)
				client, err := kubernetes.NewForConfig(&rest.Config{Host: "https://fixture.invalid", Transport: leaseOnlyTransport{}})
				Expect(err).NotTo(HaveOccurred())
				GinkgoT().Setenv("HOST_LEASE_NAMESPACE", "custom-rescans")
				hostLocker = populator.NewHostLeaseLocker(client)
			},
			want: nil,
		}),
	)

	DescribeTable("stops before rescan when the lock pool is unavailable", func(pool, want string) {
		GinkgoT().Setenv("HOST_LEASE_NAMESPACE", pool)
		client, err := kubernetes.NewForConfig(&rest.Config{Host: "https://fixture.invalid", Transport: leaseOnlyTransport{}})
		Expect(err).NotTo(HaveOccurred())
		err = populator.NewHostLeaseLocker(client).WithLock(context.Background(), "host-1", func(context.Context) error {
			Fail("unexpected rescan")
			return nil
		})
		Expect(err).To(MatchError(ContainSubstring(want)))
	},
		Entry("missing installation setting", "", "HOST_LEASE_NAMESPACE"),
		Entry("unrelated Leases denied", "leader-election", "failed to access lease API"),
	)

	It("copies an NFS file with no Kubernetes client or API token", func() {
		array := &fileArray{}
		worker, err := populator.NewNFSPopulator(array, vmwareClient, populator.CopyContext{})
		Expect(err).NotTo(HaveOccurred())
		payload := `{"name":"pv-a","volumeHandle":"file-1","volumeAttributes":{"backend":"pure_fa_file"}}`
		volume, err := populator.ParseTargetVolume(base64.StdEncoding.EncodeToString([]byte(payload)))
		Expect(err).NotTo(HaveOccurred())
		err = worker.Populate(context.Background(), "vm", "", "[ds] vm/disk.vmdk", volume, nil, make(chan uint64, 1), make(chan int, 1), make(chan error, 1))
		Expect(err).NotTo(HaveOccurred())
		Expect(array.destination.VolumeHandle).To(Equal("file-1"))
		Expect(array.destination.VolumeAttributes).To(HaveKeyWithValue("backend", "pure_fa_file"))
	})
})

type fileArray struct {
	destination populator.PersistentVolume
}

// NFSCopy records the requested destination.
func (a *fileArray) NFSCopy(_ vmware.Client, _, _ string, pv populator.PersistentVolume, _ chan<- uint64) error {
	a.destination = pv
	return nil
}

// The synthetic API denies PV, PVC and all other non-lease operations.
type leaseOnlyTransport struct{}

// RoundTrip permits only the expected Lease requests.
func (leaseOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	code, body := http.StatusForbidden, `{"kind":"Status","status":"Failure","reason":"Forbidden","code":403}`
	if strings.HasPrefix(req.URL.Path, "/apis/coordination.k8s.io/v1/namespaces/custom-rescans/leases") {
		switch req.Method {
		case http.MethodGet:
			code, body = http.StatusNotFound, `{"kind":"Status","status":"Failure","reason":"NotFound","code":404}`
		case http.MethodPost, http.MethodPut:
			code, body = http.StatusOK, `{"kind":"Lease","apiVersion":"coordination.k8s.io/v1","metadata":{"name":"esxi-lock-hostsystem-host-1000-slot-0"}}`
		}
	}
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

var _ = DescribeTable("registered copy method", func(actual, expected string, supported bool) {
	copyCtx := populator.CopyContext{CloneMethod: actual}
	err := copyCtx.ValidateMethod(expected)
	if supported {
		Expect(err).NotTo(HaveOccurred())
	} else {
		Expect(err).To(HaveOccurred())
	}
}, Entry("direct VVol", "vvol", "vvol", true), Entry("XCOPY fallback after a backing change", "vib", "rdm", false), Entry("direct copy after an XCOPY registration", "rdm", "ssh", false), Entry("different direct method", "vvol", "nfs", false))
