package launchevents

import (
	"errors"
	"syscall"
)

// ReasonForStartError classifies an error from starting an agent's process by its errno.
// E2BIG means the arguments and environment exceed the kernel's limit; every other failure to
// start the program (ENOENT, EACCES, ENOEXEC, ...) is exec_failed.
func ReasonForStartError(err error) Reason {
	var errno syscall.Errno
	if errors.As(err, &errno) && errno == syscall.E2BIG {
		return ReasonLaunchConfigTooLarge
	}
	return ReasonExecFailed
}
