package engine

// proc.go — /proc based process tree helpers for the rootless runtime.

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// SessionMembers lists all live pids whose session id == sid.
func SessionMembers(sid int) []int {
	return scanProc(func(pid, ppid, pgid, psid int) bool {
		return psid == sid
	})
}

// PgidOf returns the pgid of pid.
func PgidOf(pid int) int {
	_, _, pgid, _ := statLine(pid)
	return pgid
}

// FirstChild returns the first live direct child pid of pid (retries).
func FirstChild(pid int, timeout time.Duration) int {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if p := scanFirst(func(_, ppid, _, _ int) bool { return ppid == pid }); p > 0 {
			return p
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0
}

func scanFirst(match func(pid, ppid, pgid, sid int) bool) int {
	pids := scanProc(match)
	if len(pids) > 0 {
		return pids[0]
	}
	return 0
}

// scanProc walks /proc and returns pids matching the filter, sorted.
func scanProc(match func(pid, ppid, pgid, sid int) bool) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		ppid, pgid, sid, ok := statLine(pid)
		if !ok {
			continue
		}
		if match(pid, ppid, pgid, sid) {
			out = append(out, pid)
		}
	}
	// sort ascending
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// statLine reads /proc/<pid>/stat -> (ppid, pgid, sid, ok).
func statLine(pid int) (int, int, int, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, 0, false
	}
	s := string(data)
	// comm may contain spaces/parens: find the last ')'
	i := strings.LastIndex(s, ")")
	if i < 0 || i+2 >= len(s) {
		return 0, 0, 0, false
	}
	fields := strings.Fields(s[i+2:])
	// fields[0]=state fields[1]=ppid fields[2]=pgrp fields[3]=session
	if len(fields) < 4 {
		return 0, 0, 0, false
	}
	ppid, _ := strconv.Atoi(fields[1])
	pgid, _ := strconv.Atoi(fields[2])
	sid, _ := strconv.Atoi(fields[3])
	return ppid, pgid, sid, true
}

// KillSession sends sig to every live process in the session sid.
func KillSession(sid int, sig syscall.Signal) {
	for _, pid := range SessionMembers(sid) {
		syscall.Kill(pid, sig)
	}
}

// KillGroup sends sig to a process group (negative pid), plus members scan
// fallback for exotic groups.
func KillGroup(pgid int, sig syscall.Signal) {
	if pgid > 0 {
		syscall.Kill(-pgid, sig)
	}
}

// WaitGone waits until no process remains in the session.
func WaitGone(sid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if len(SessionMembers(sid)) == 0 {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return len(SessionMembers(sid)) == 0
}
