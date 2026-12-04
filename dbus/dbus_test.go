// Copyright 2015 CoreOS, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package dbus

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestNeedsEscape(t *testing.T) {
	// Anything not 0-9a-zA-Z should always be escaped
	for want, vals := range map[bool][]byte{
		false: {'a', 'b', 'z', 'A', 'Q', '1', '4', '9'},
		true:  {'#', '%', '$', '!', '.', '_', '-', '%', '\\'},
	} {
		for i := 1; i < 10; i++ {
			for _, b := range vals {
				got := needsEscape(i, b)
				if got != want {
					t.Errorf("needsEscape(%d, %c) returned %t, want %t", i, b, got, want)
				}
			}
		}
	}

	// 0-9 in position 0 should be escaped
	for want, vals := range map[bool][]byte{
		false: {'A', 'a', 'e', 'x', 'Q', 'Z'},
		true:  {'0', '4', '5', '9'},
	} {
		for _, b := range vals {
			got := needsEscape(0, b)
			if got != want {
				t.Errorf("needsEscape(0, %c) returned %t, want %t", b, got, want)
			}
		}
	}
}

func TestPathBusEscape(t *testing.T) {
	for in, want := range map[string]string{
		"":                   "_",
		"foo.service":        "foo_2eservice",
		"foobar":             "foobar",
		"woof@woof.service":  "woof_40woof_2eservice",
		"0123456":            "_30123456",
		"account_db.service": "account_5fdb_2eservice",
		"got-dashes":         "got_2ddashes",
	} {
		got := PathBusEscape(in)
		if got != want {
			t.Errorf("bad result for PathBusEscape(%s): got %q, want %q", in, got, want)
		}
	}
}

func TestPathBusUnescape(t *testing.T) {
	for in, want := range map[string]string{
		"_":                      "",
		"foo_2eservice":          "foo.service",
		"foobar":                 "foobar",
		"woof_40woof_2eservice":  "woof@woof.service",
		"_30123456":              "0123456",
		"account_5fdb_2eservice": "account_db.service",
		"got_2ddashes":           "got-dashes",
		"foobar_":                "foobar_",
		"foobar_2":               "foobar_2",
	} {
		got := pathBusUnescape(in)
		if got != want {
			t.Errorf("bad result for pathBusUnescape(%s): got %q, want %q", in, got, want)
		}
	}
}

func TestBusErrors(t *testing.T) {
	dialErr := func(errno syscall.Errno) error {
		// As returned by dbus.Dial.
		return &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", errno)}
	}
	limitsExceeded := dbus.Error{Name: "org.freedesktop.DBus.Error.LimitsExceeded"}

	for _, tc := range []struct {
		err  error
		busy bool
	}{
		{err: nil},
		{err: errors.New("some error")},
		{err: dialErr(syscall.EAGAIN), busy: true},
		{err: dialErr(syscall.ENOENT)},
		{err: dialErr(syscall.ECONNREFUSED)},
		{err: dialErr(syscall.EACCES)},
		{
			// As returned by Auth when dbus-broker drops the connection.
			err:  &net.OpError{Op: "read", Net: "unix", Err: os.NewSyscallError("read", syscall.ECONNRESET)},
			busy: true,
		},
		{err: &net.OpError{Op: "write", Net: "unix", Err: os.NewSyscallError("sendmsg", syscall.EPIPE)}, busy: true},
		{err: io.EOF, busy: true},
		{err: limitsExceeded, busy: true},
		{err: fmt.Errorf("wrapped: %w", limitsExceeded), busy: true},
		{err: dbus.Error{Name: "org.freedesktop.DBus.Error.AccessDenied"}},
	} {
		if got := isBusy(tc.err); got != tc.busy {
			t.Errorf("isBusy(%v) = %v, want %v", tc.err, got, tc.busy)
		}
	}
}

// hasErr is like errors.Is, but also works for non-comparable errors
// such as dbus.Error.
func hasErr(err, target error) bool {
	return err != nil && strings.HasSuffix(err.Error(), target.Error())
}

func TestNewWithFallback(t *testing.T) {
	defer func(d time.Duration) { busyRetryDelay = d }(busyRetryDelay)
	busyRetryDelay = time.Millisecond

	noBus := &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", syscall.ENOENT)}
	busy := &net.OpError{Op: "dial", Net: "unix", Err: os.NewSyscallError("connect", syscall.EAGAIN)}
	limitsExceeded := dbus.Error{Name: "org.freedesktop.DBus.Error.LimitsExceeded"}
	other := errors.New("some error")
	busyForever := make([]error, busyRetries+1)
	for i := range busyForever {
		busyForever[i] = limitsExceeded
	}

	for _, tc := range []struct {
		name        string
		notRoot     bool
		systemErrs  []error // Errors to return, in order; then succeed.
		wantErr     error
		wantBusy    bool // Whether wantErr is wrapped in ErrBusy.
		wantSystem  int
		wantSystemd int
	}{
		{name: "success", wantSystem: 1},
		{name: "no bus", systemErrs: []error{noBus}, wantSystem: 1, wantSystemd: 1},
		{name: "no bus, not root", notRoot: true, systemErrs: []error{noBus}, wantErr: noBus, wantSystem: 1},
		{name: "other error", systemErrs: []error{other}, wantSystem: 1, wantSystemd: 1},
		{name: "other error, not root", notRoot: true, systemErrs: []error{other}, wantErr: other, wantSystem: 1},
		{name: "busy", systemErrs: []error{busy, limitsExceeded}, wantSystem: 3},
		{name: "busy, not root", notRoot: true, systemErrs: []error{limitsExceeded}, wantSystem: 2},
		{name: "busy, then no bus", systemErrs: []error{busy, noBus}, wantSystem: 2, wantSystemd: 1},
		{name: "busy forever", systemErrs: busyForever, wantErr: limitsExceeded, wantBusy: true, wantSystem: busyRetries + 1},
		{name: "busy forever, not root", notRoot: true, systemErrs: busyForever, wantErr: limitsExceeded, wantBusy: true, wantSystem: busyRetries + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var system, systemd int
			want := &Conn{}
			newSystem := func(context.Context) (*Conn, error) {
				system++
				if system <= len(tc.systemErrs) {
					return nil, tc.systemErrs[system-1]
				}
				return want, nil
			}
			newSystemd := func(context.Context) (*Conn, error) {
				systemd++
				return want, nil
			}

			conn, err := newWithFallback(t.Context(), newSystem, newSystemd, !tc.notRoot)
			if tc.wantErr != nil {
				if !hasErr(err, tc.wantErr) {
					t.Errorf("got error %v, want %v", err, tc.wantErr)
				}
				if got := errors.Is(err, ErrBusy); got != tc.wantBusy {
					t.Errorf("errors.Is(%v, ErrBusy) = %v, want %v", err, got, tc.wantBusy)
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			} else if conn != want {
				t.Error("got wrong connection")
			}
			if system != tc.wantSystem || systemd != tc.wantSystemd {
				t.Errorf("got %d system bus and %d private socket calls, want %d and %d",
					system, systemd, tc.wantSystem, tc.wantSystemd)
			}
		})
	}

	t.Run("context canceled", func(t *testing.T) {
		busyRetryDelay = time.Hour
		ctx, cancel := context.WithCancel(t.Context())
		system := 0
		newSystem := func(context.Context) (*Conn, error) {
			system++
			cancel()
			return nil, limitsExceeded
		}
		_, err := newWithFallback(ctx, newSystem, nil, true)
		if !hasErr(err, limitsExceeded) || !errors.Is(err, ErrBusy) || !errors.Is(err, context.Canceled) {
			t.Errorf("got error %v, want %v wrapped in ErrBusy and context.Canceled", err, limitsExceeded)
		}
		if system != 1 {
			t.Errorf("got %d system bus calls, want 1", system)
		}
	})
}
