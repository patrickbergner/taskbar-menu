//go:build windows

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Windows can take the better part of a minute to give up on a network share
// that is not there, and whatever touches the share waits for it: listing a
// folder, but also looking up the icon of a file on it. On the UI thread that
// is a frozen menu. So a share is asked whether it is there before anything on
// it is touched, on a goroutine of its own, and waited for only briefly.

const (
	// shareTimeout is how long an answer is waited for.
	shareTimeout = 500 * time.Millisecond

	// shareTTL is how long an answer is good for.
	shareTTL = 10 * time.Second
)

// shareState is what is known about one share.
type shareState struct {
	reachable bool
	at        time.Time     // when that was last known; zero before the first answer
	asking    chan struct{} // closed with the answer to the question under way; nil when there is none
}

var (
	sharesMu sync.Mutex
	shares   = map[string]*shareState{}
)

// askShare is a seam, so that a test needs no network share, dead or alive.
var askShare = func(root string) error {
	_, err := os.Stat(root)
	return err
}

// shareReachable reports whether a path can be touched without the risk of a
// long wait. That is always so for a local one.
//
// It takes up to shareTimeout itself, but only for a share that is new or
// worked the last time. One that did not answer is asked again in the
// background while the answer stays no, so being away from the office network
// costs the wait once and not on every show.
func shareReachable(path string) bool {
	root := shareRoot(path)
	if root == "" {
		return true
	}

	sharesMu.Lock()
	s := shares[root]
	if s == nil {
		s = &shareState{}
		shares[root] = s
	}
	if time.Since(s.at) < shareTTL {
		defer sharesMu.Unlock()
		return s.reachable
	}
	if s.asking == nil {
		s.asking = make(chan struct{})
		go s.ask(root, s.asking)
	}
	answered, wait := s.asking, s.reachable || s.at.IsZero()
	sharesMu.Unlock()
	if !wait {
		return false
	}

	timer := time.NewTimer(shareTimeout)
	defer timer.Stop()
	select {
	case <-answered:
		sharesMu.Lock()
	case <-timer.C:
		sharesMu.Lock()
		if s.asking == answered { // still no answer: a no for now
			s.reachable, s.at = false, time.Now()
			logf("share %s: no answer within %v", root, shareTimeout)
		}
	}
	defer sharesMu.Unlock()
	return s.reachable
}

// ask puts the question to Windows and stays with it however long that takes.
func (s *shareState) ask(root string, answered chan struct{}) {
	err := askShare(root)
	sharesMu.Lock()
	defer sharesMu.Unlock()
	// A share whose root may not be read is there all the same.
	s.reachable = err == nil || errors.Is(err, fs.ErrPermission)
	s.at, s.asking = time.Now(), nil
	close(answered)
}

// shareRoot returns the share or the mapped network drive a path is on, or ""
// for a local path.
func shareRoot(path string) string {
	vol := filepath.VolumeName(filepath.FromSlash(path))
	switch {
	case strings.HasPrefix(vol, `\\?\`), strings.HasPrefix(vol, `\\.\`):
		return ""
	case strings.HasPrefix(vol, `\\`):
		return strings.ToLower(vol) + `\`
	case len(vol) == 2 && driveType(vol+`\`) == driveRemote:
		return strings.ToLower(vol) + `\`
	}
	return ""
}
