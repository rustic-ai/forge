//go:build !linux

package supervisor

import gopsprocess "github.com/shirou/gopsutil/v4/process"

// processStartTime is a process's start time as the OS reports it, in ms since the epoch.
func processStartTime(pid int) (int64, error) {
	p, err := gopsprocess.NewProcess(int32(pid))
	if err != nil {
		return 0, err
	}
	return p.CreateTime()
}
