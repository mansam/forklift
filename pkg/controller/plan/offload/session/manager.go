// Package session manages FlashSystem logins in the protected destination
// namespace. Only the host installation is supported. Source credentials and
// sessions always come from the same cluster and never from a remote client.
package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	k8serr "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	api "github.com/kubev2v/forklift/pkg/apis/forklift/v1beta1"
	"github.com/kubev2v/forklift/pkg/controller/plan/offload/work"
	"github.com/kubev2v/forklift/pkg/storage/flashsystem"
)

const (
	denied                      = "forklift.konveyor.io/denied-revision"
	consumer                    = "forklift.konveyor.io/consumer-"
	nextProbe                   = "forklift.konveyor.io/login-probe-after"
	lockUntil                   = "forklift.konveyor.io/login-until"
	prefix                      = "offload-session-"
	sessionType core.SecretType = "forklift.konveyor.io/flashsystem"
	revision                    = "forklift.konveyor.io/login-revision"
)

var (
	errChanged = errors.New("FlashSystem credential identity changed or unavailable")
	errSession = errors.New("unable to reconcile protected FlashSystem session")
)

// Manager uses live Kubernetes reads for both sides of the credential binding.
type Manager struct {
	kube      kubernetes.Interface
	namespace string
	Transport http.RoundTripper
}

// New manages sessions only in the installed namespace.
func New(kube kubernetes.Interface, namespace string) *Manager {
	return &Manager{kube: kube, namespace: namespace}
}

// IdentityChanged signals that an existing worker must stop.
func (m *Manager) IdentityChanged(err error) bool { return errors.Is(err, errChanged) }

type credential struct {
	client                            *flashsystem.Client
	account, password, name, revision string
}

func (m *Manager) read(ctx context.Context, record *work.Record, disk *core.Secret) (login credential, err error) {
	ref := record.ArraySecret
	s, err := m.kube.CoreV1().Secrets(ref.Namespace).Get(ctx, ref.Name, meta.GetOptions{})
	switch {
	case k8serr.IsNotFound(err):
		return login, errChanged
	case err != nil:
		return login, errSession
	case s.UID == "" || s.DeletionTimestamp != nil || s.ResourceVersion == "":
		return login, errChanged
	}
	host, alias := string(s.Data["STORAGE_HOSTNAME"]), string(s.Data["management_address"])
	if host == "" {
		host = alias
	}
	if (alias != "" && alias != host) || host != string(disk.Data["STORAGE_HOSTNAME"]) ||
		string(s.Data["STORAGE_SKIP_SSL_VERIFICATION"]) != string(disk.Data["STORAGE_SKIP_SSL_VERIFICATION"]) {
		return login, errChanged
	}
	login.account, login.password = string(s.Data["STORAGE_USERNAME"]), string(s.Data["STORAGE_PASSWORD"])
	if login.account == "" && login.password == "" {
		login.account, login.password = string(s.Data["username"]), string(s.Data["password"])
	} else if len(s.Data["username"]) > 0 || len(s.Data["password"]) > 0 {
		return login, errChanged
	}
	if login.account == "" || login.password == "" {
		return login, errChanged
	}
	skip := string(s.Data["STORAGE_SKIP_SSL_VERIFICATION"]) == "true"
	login.client, err = flashsystem.New(host, skip)
	if err != nil {
		return login, errChanged
	}
	if m.Transport != nil {
		login.client.HTTP.Transport = m.Transport
	}
	// The installation's own Secret namespace scopes the key to this cluster.
	// The UID is deliberately resolved afresh, independent of map approval.
	key, _ := json.Marshal([]any{"host", m.namespace, s.UID, login.client.BaseURL, login.account, skip})
	sum := sha256.Sum256(key)
	login.name = prefix + hex.EncodeToString(sum[:20])
	login.revision = s.ResourceVersion
	return
}

// Ensure chooses the session before launch and reconciles it while a worker runs.
// Callers must first authorize the protected record and its target.
func (m *Manager) Ensure(ctx context.Context, cm *core.ConfigMap, disk *core.Secret, pod *core.Pod, rejected int64) (name string, err error) {
	record, err := work.Parse(cm)
	if err != nil || m.namespace == "" || cm.Namespace != m.namespace || cm.DeletionTimestamp != nil ||
		record.Spec.StorageVendorProduct != string(api.StorageVendorProductFlashSystem) ||
		disk.Namespace != m.namespace || disk.Name != work.SecretName(record.TargetUID) || disk.UID == "" || disk.DeletionTimestamp != nil || !meta.IsControlledBy(disk, cm) {
		return "", errChanged
	}
	for _, key := range []string{"STORAGE_USERNAME", "STORAGE_PASSWORD", "STORAGE_TOKEN", "username", "password", "token"} {
		if len(disk.Data[key]) > 0 {
			return "", errChanged
		}
	}
	login, err := m.read(ctx, &record, disk)
	if err != nil {
		return "", err
	}
	defer login.client.HTTP.CloseIdleConnections()
	if pod != nil {
		if pod.Namespace != m.namespace || pod.Name != work.WorkerName(record.TargetUID) || pod.UID == "" || !meta.IsControlledBy(pod, cm) || pod.DeletionTimestamp != nil || !mounted(pod, login.name) {
			return "", errChanged
		}
	}
	if rejected > 0 {
		if pod == nil || pod.Status.Phase != core.PodRunning {
			return "", errSession
		}
		live, readErr := m.kube.CoreV1().Pods(m.namespace).Get(ctx, pod.Name, meta.GetOptions{})
		if readErr != nil || live.UID != pod.UID || live.Status.Phase != core.PodRunning || live.DeletionTimestamp != nil || !meta.IsControlledBy(live, cm) || !mounted(live, login.name) {
			return "", errSession
		}
	}
	secrets := m.kube.CoreV1().Secrets(m.namespace)
	s, err := secrets.Get(ctx, login.name, meta.GetOptions{})

	if err != nil && !k8serr.IsNotFound(err) {
		return "", errSession
	}
	var current flashsystem.Session
	var probe bool
	claim := consumer + string(disk.UID)
	deadline := time.Now().Add(70 * time.Second).UTC().Format(time.RFC3339)
	if k8serr.IsNotFound(err) {
		s = &core.Secret{ObjectMeta: meta.ObjectMeta{Namespace: m.namespace, Name: login.name, Annotations: map[string]string{lockUntil: deadline, claim: disk.Name}}, Type: sessionType}
		s, err = secrets.Create(ctx, s, meta.CreateOptions{})
	} else {
		if s.Type != sessionType || s.DeletionTimestamp != nil || s.Annotations == nil {
			return "", errSession
		}
		if s.Annotations[denied] == login.revision {
			return "", flashsystem.ErrDenied
		}
		expiry, parseErr := time.Parse(time.RFC3339, s.Annotations[lockUntil])
		if s.Annotations[lockUntil] != "" && (parseErr != nil || time.Now().Before(expiry)) {
			return "", errSession
		}
		if len(s.Data) > 0 {
			if len(s.Data) != 1 || json.Unmarshal(s.Data[flashsystem.File], &current) != nil || !flashsystem.ValidToken(current.Token) || current.Generation <= 0 {
				return "", errSession
			}
			if s.Annotations[revision] == login.revision {
				after, _ := time.Parse(time.RFC3339, s.Annotations[nextProbe])
				if rejected != current.Generation || time.Now().Before(after) {
					if s.Annotations[claim] != disk.Name {
						s.Annotations[claim] = disk.Name
						_, err = secrets.Update(ctx, s, meta.UpdateOptions{})
						if err != nil {
							return "", errSession
						}
					}
					return login.name, nil
				}
				probe = true
			}
		}
		s.Annotations[claim] = disk.Name
		s.Annotations[lockUntil] = deadline
		s, err = secrets.Update(ctx, s, meta.UpdateOptions{})
	}
	if err != nil {
		return "", errSession
	}

	// The create/update above is the cross-replica lock. Its resource version
	// fences publication even if a suspended reconciler outlives its deadline.
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if probe {
		expired, probeErr := login.client.Expired(ctx, current.Token)
		if probeErr != nil {
			return "", probeErr
		}
		s.Annotations[nextProbe] = time.Now().Add(30 * time.Second).UTC().Format(time.RFC3339)
		if !expired {
			delete(s.Annotations, lockUntil)
			_, err = secrets.Update(ctx, s, meta.UpdateOptions{})
			if err != nil {
				return "", errSession
			}
			return login.name, nil
		}
	}
	token, err := login.client.Login(ctx, login.account, login.password)
	if errors.Is(err, flashsystem.ErrDenied) {
		s.Annotations[denied] = login.revision
		delete(s.Annotations, lockUntil)
		_, saveErr := secrets.Update(ctx, s, meta.UpdateOptions{})
		if saveErr != nil {
			return "", errors.Join(err, errSession)
		}
		return "", err
	}
	if err != nil {
		return "", err
	}
	latest, err := m.read(ctx, &record, disk)
	if err != nil {
		return "", err
	}
	if latest.name != login.name {
		return "", errChanged
	}
	if latest.revision != login.revision {
		return "", errSession
	}
	data, _ := json.Marshal(flashsystem.Session{Generation: current.Generation + 1, Token: token})
	s.Data = map[string][]byte{flashsystem.File: data}
	delete(s.Annotations, lockUntil)
	delete(s.Annotations, denied)
	s.Annotations[revision] = login.revision
	_, err = secrets.Update(ctx, s, meta.UpdateOptions{})
	if err != nil {
		return "", errSession
	}
	return login.name, nil
}

// Mount projects one file. A directory mount lets kubelet atomically replace it.
func (m *Manager) Mount(spec *core.PodSpec, name string) {
	spec.Volumes = append(spec.Volumes, core.Volume{Name: "flashsystem", VolumeSource: core.VolumeSource{Secret: &core.SecretVolumeSource{
		SecretName: name, Items: []core.KeyToPath{{Key: flashsystem.File, Path: flashsystem.File}},
	}}})
	worker := &spec.Containers[0]
	worker.VolumeMounts = append(worker.VolumeMounts, core.VolumeMount{Name: "flashsystem", MountPath: flashsystem.Directory, ReadOnly: true})
}

func mounted(pod *core.Pod, name string) bool {
	for _, v := range pod.Spec.Volumes {
		if v.Name == "flashsystem" && v.Secret != nil && v.Secret.SecretName == name {
			return true
		}
	}
	return false
}

// RejectedGeneration extracts a single unlabelled worker hint.
func (m *Manager) RejectedGeneration(body string) (generation int64) {
	for line := range strings.SplitSeq(body, "\n") {
		value, found := strings.CutPrefix(line, flashsystem.RejectionMetric+" ")
		if !found {
			continue
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n <= 0 || generation != 0 {
			return 0
		}
		generation = n
	}
	return
}

// Sweep releases disk reservations after protected credential cleanup. List
// sessions first and fence deletion by version so a new reservation wins
// against an overlapping sweep or controller restart.
func (m *Manager) Sweep(ctx context.Context) (err error) {
	if m.namespace == "" {
		return errSession
	}
	secrets := m.kube.CoreV1().Secrets(m.namespace)
	list, err := secrets.List(ctx, meta.ListOptions{FieldSelector: "type=" + string(sessionType)})
	if err != nil {
		return errSession
	}
	if len(list.Items) == 0 {
		return nil
	}
	pods, err := m.kube.CoreV1().Pods(m.namespace).List(ctx, meta.ListOptions{})
	if err != nil {
		return errSession
	}
	for i := range list.Items {
		s := &list.Items[i]
		if s.Type != sessionType || !strings.HasPrefix(s.Name, prefix) || s.DeletionTimestamp != nil {
			continue
		}
		changed, used := false, false
		for key, name := range s.Annotations {
			uid, found := strings.CutPrefix(key, consumer)
			if !found {
				continue
			}
			disk, readErr := secrets.Get(ctx, name, meta.GetOptions{})
			switch {
			case k8serr.IsNotFound(readErr):
			case readErr != nil:
				return errSession
			case string(disk.UID) == uid:
				used = true
				continue
			}
			delete(s.Annotations, key)
			changed = true
		}
		for j := range pods.Items {
			pod := &pods.Items[j]
			if pod.Status.Phase != core.PodSucceeded && pod.Status.Phase != core.PodFailed && mounted(pod, s.Name) {
				used = true
				break
			}
		}
		if !used {
			err = secrets.Delete(ctx, s.Name, meta.DeleteOptions{Preconditions: &meta.Preconditions{UID: &s.UID, ResourceVersion: &s.ResourceVersion}})
		} else if changed && s.Annotations[lockUntil] == "" {
			_, err = secrets.Update(ctx, s, meta.UpdateOptions{})
		}
		if err != nil && !k8serr.IsNotFound(err) {
			return errSession
		}
	}
	return nil
}
