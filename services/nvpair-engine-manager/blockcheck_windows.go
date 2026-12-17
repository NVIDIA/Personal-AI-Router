// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"math"

	"golang.org/x/sys/windows"
)

// stillActive is Win32 STILL_ACTIVE (winbase.h), not declared by x/sys.
const stillActive = 259

// procGetTickCount64 is the kernel32 export x/sys/windows does not wrap.
var procGetTickCount64 = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetTickCount64")

// systemBootTime answers when the system last started (100 ns FILETIME
// ticks since 1601): the current time less the milliseconds since boot,
// which include time asleep - the same recipe as Strata's winproc.boot_time.
func systemBootTime() (int64, bool) {
	var now windows.Filetime
	windows.GetSystemTimePreciseAsFileTime(&now)
	current := int64(now.HighDateTime)<<32 | int64(now.LowDateTime)
	uptime, _, _ := procGetTickCount64.Call()
	uptimeTicks := int64(uptime) * 10_000
	if current <= 0 || uptimeTicks <= 0 {
		return 0, false
	}
	return current - uptimeTicks, true
}

// markerProcessLive answers the same handle query Strata's winproc.pid_alive
// makes: os/kill semantics would END the process on Windows, so liveness is
// OpenProcess plus GetExitCodeProcess, and a recorded creation time
// (GetProcessTimes) tells the recorded process from a later one that reused
// the number.
func markerProcessLive(pid int64, started int64, haveStarted bool) bool {
	if pid <= 0 || pid > math.MaxUint32 {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// Denied access can only be a protected process that exists; the
		// recorded creation time against the last boot says whether it can
		// still be the marker's process.
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return false
		}
		boot, haveBoot := systemBootTime()
		return presentOnDenial(started, haveStarted, boot, haveBoot)
	}
	defer windows.CloseHandle(handle)
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil || code != stillActive {
		return false
	}
	if !haveStarted || started <= 0 {
		// A marker recording 0 recorded no creation time, which is the same
		// case as the field being absent and is decided the same way: the live
		// PID alone. Reading it as a creation time to compare would call every
		// such marker stale and refuse to start while its owner is running -
		// and the access-denied branch below already treats a non-positive
		// value as nothing to compare, so the two now agree.
		return true
	}
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return false
	}
	created := int64(creation.HighDateTime)<<32 | int64(creation.LowDateTime)
	return created == started
}
