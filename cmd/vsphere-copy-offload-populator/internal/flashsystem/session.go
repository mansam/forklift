package flashsystem

import (
	"encoding/json"
	"errors"
	"os"
	"time"

	auth "github.com/kubev2v/forklift/pkg/storage/flashsystem"
)

// Projection follows kubelet's atomic replacement of a single session file.
// Report sends a rejected generation and clears it with zero when done.
type Projection struct {
	Path    string
	Timeout time.Duration
	Report  func(int64)
}

func (p *Projection) read(rejected int64) (session auth.Session, err error) {
	timeout := time.NewTimer(p.Timeout)
	defer timeout.Stop()
	reported := false
	for {
		data, readErr := os.ReadFile(p.Path)
		session = auth.Session{}
		if readErr != nil || json.Unmarshal(data, &session) != nil || !auth.ValidToken(session.Token) || session.Generation <= 0 {
			return auth.Session{}, errors.New("invalid FlashSystem session projection")
		}
		if session.Generation > rejected {
			return session, nil
		}
		if !reported {
			reported = true
			p.Report(rejected)
			defer p.Report(0)
			continue
		}
		select {
		case <-timeout.C:
			return auth.Session{}, errors.New("timed out waiting for FlashSystem session projection")
		case <-time.After(time.Second):
		}
	}
}
