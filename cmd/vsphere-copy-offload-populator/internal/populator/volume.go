package populator

import (
	"encoding/base64"
	"encoding/json"
	"strings"

	liberr "github.com/kubev2v/forklift/pkg/lib/error"
)

// ParseTargetVolume reads the controller's verified destination.
func ParseTargetVolume(value string) (pv PersistentVolume, err error) {
	if value == "" {
		err = liberr.New("missing required --target-volume")
		return
	}
	data, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		err = liberr.New("invalid --target-volume encoding")
		return
	}
	err = json.Unmarshal(data, &pv)
	if err != nil {
		err = liberr.New("invalid --target-volume data")
		return
	}
	if strings.TrimSpace(pv.Name) == "" || strings.TrimSpace(pv.VolumeHandle) == "" {
		err = liberr.New("--target-volume requires a PV name and CSI volume handle")
	}
	return
}
