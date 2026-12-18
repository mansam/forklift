package flashsystem

const (
	Directory       = "/var/run/forklift/flashsystem"
	File            = "session.json"
	RejectionMetric = "vsphere_xcopy_flashsystem_rejected_generation"
)

// Session is the complete contents of a projected session file.
type Session struct {
	Generation int64  `json:"generation"`
	Token      string `json:"token"`
}
