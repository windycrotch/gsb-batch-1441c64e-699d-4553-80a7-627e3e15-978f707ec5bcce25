package worker

import "time"

// Worker constants.
const (
	ProgressInterval = time.Second * 5
	// CancelPollInterval is how often a running encode checks for cancellation.
	// It is shorter than ProgressInterval so a cancel stops encoding promptly.
	CancelPollInterval = time.Second
)

// Worker variables.
var (
	AlertMessageFormat = `
*Encode Successful!* :tada:\n
"*Job ID*: %s:\n"
"*Preset*: %s\n"
"*Source*: %s\n"
"*Destination*: %s\n\n"
`
)
