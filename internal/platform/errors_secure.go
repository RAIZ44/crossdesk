package platform

import "errors"

// ErrSecureInput is returned (possibly wrapped, so test with errors.Is) by
// SetGrab(true, _) on macOS when Secure Event Input is enabled: a focused
// password field, a sudo prompt, a password manager, or Terminal's "Secure
// Keyboard Entry" while Terminal is frontmost. In that state macOS does not
// deliver keyboard events to event taps, so keystrokes could be neither
// suppressed nor forwarded; they would go to the focused Mac field instead.
// The wrapped message names the process holding secure input when macOS
// reports it.
//
// Limitation: if secure input turns on while already grabbed, keyboard input
// silently stops reaching the handler (mouse input keeps working) and may be
// typed into the Mac app that enabled it. Callers that care can poll
// SecureInputReporter while grabbed.
var ErrSecureInput = errors.New("platform: macOS Secure Event Input is enabled (a password field or Terminal's Secure Keyboard Entry); keyboard input cannot be captured")

// SecureInputReporter is optionally implemented by a Platform (macOS) that
// can tell whether keyboard capture is currently blinded by secure input.
// Use a type assertion: other platforms do not implement it.
type SecureInputReporter interface {
	SecureInputEnabled() bool
}
