//go:build !windows

package utils

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"go.uber.org/zap"
)

func TestRestoreFileOwnershipOf_SudoUIDAndGID(t *testing.T) {
	type chownCall struct {
		f   *os.File
		uid int
		gid int
	}

	origGeteuid := permGeteuid
	origFchown := permFchown
	t.Cleanup(func() {
		permGeteuid = origGeteuid
		permFchown = origFchown
	})

	cases := []struct {
		name     string
		euid     int
		sudoUser string
		sudoUID  string
		sudoGID  string
		chownErr error
		logger   *zap.Logger
		want     *chownCall
	}{
		{
			name:     "root_with_sudo_uid_and_gid_without_sudo_user",
			euid:     0,
			sudoUser: "",
			sudoUID:  "1001",
			sudoGID:  "1002",
			logger:   zap.NewNop(),
			want:     &chownCall{uid: 1001, gid: 1002},
		},
		{
			name:     "root_with_sudo_user_uid_gid",
			euid:     0,
			sudoUser: "alice",
			sudoUID:  "1001",
			sudoGID:  "1001",
			logger:   zap.NewNop(),
			want:     &chownCall{uid: 1001, gid: 1001},
		},
		{
			name:     "root_with_gid_zero",
			euid:     0,
			sudoUser: "",
			sudoUID:  "1001",
			sudoGID:  "0",
			logger:   zap.NewNop(),
			want:     &chownCall{uid: 1001, gid: 0},
		},
		{
			name:     "root_missing_sudo_gid_keeps_group",
			euid:     0,
			sudoUser: "",
			sudoUID:  "1001",
			sudoGID:  "",
			logger:   zap.NewNop(),
			want:     &chownCall{uid: 1001, gid: -1},
		},
		{
			name:     "root_invalid_sudo_gid_keeps_group",
			euid:     0,
			sudoUser: "",
			sudoUID:  "1001",
			sudoGID:  "2147483648",
			logger:   zap.NewNop(),
			want:     &chownCall{uid: 1001, gid: -1},
		},
		{
			name:     "root_empty_sudo_uid_noop",
			euid:     0,
			sudoUser: "alice",
			sudoUID:  "",
			sudoGID:  "1001",
			logger:   zap.NewNop(),
		},
		{
			name:     "root_zero_sudo_uid_refused",
			euid:     0,
			sudoUser: "root",
			sudoUID:  "0",
			sudoGID:  "0",
			logger:   zap.NewNop(),
		},
		{
			name:     "root_negative_sudo_uid_refused",
			euid:     0,
			sudoUser: "",
			sudoUID:  "-1",
			sudoGID:  "1001",
			logger:   zap.NewNop(),
		},
		{
			name:     "root_overflow_sudo_uid_refused",
			euid:     0,
			sudoUser: "",
			sudoUID:  "2147483648",
			sudoGID:  "1001",
			logger:   zap.NewNop(),
		},
		{
			name:     "root_uint32_max_sudo_uid_refused",
			euid:     0,
			sudoUser: "",
			sudoUID:  "4294967295",
			sudoGID:  "1001",
			logger:   zap.NewNop(),
		},
		{
			name:     "non_root_ignores_sudo_uid",
			euid:     1000,
			sudoUser: "alice",
			sudoUID:  "2000",
			sudoGID:  "2000",
			logger:   zap.NewNop(),
		},
		{
			name:     "root_nil_logger_with_chown_error_no_panic",
			euid:     0,
			sudoUser: "",
			sudoUID:  "1001",
			sudoGID:  "1002",
			chownErr: syscall.EPERM,
			logger:   nil,
			want:     &chownCall{uid: 1001, gid: 1002},
		},
	}

	dir := t.TempDir()
	f, err := os.CreateTemp(dir, "prof-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SUDO_USER", tc.sudoUser)
			t.Setenv("SUDO_UID", tc.sudoUID)
			t.Setenv("SUDO_GID", tc.sudoGID)

			var calls []chownCall
			permGeteuid = func() int { return tc.euid }
			permFchown = func(file *os.File, uid, gid int) error {
				calls = append(calls, chownCall{f: file, uid: uid, gid: gid})
				return tc.chownErr
			}

			RestoreFileOwnershipOf(tc.logger, f, f.Name())

			if tc.want == nil {
				if len(calls) != 0 {
					t.Fatalf("fchown calls = %+v, want none", calls)
				}
				return
			}
			if len(calls) != 1 {
				t.Fatalf("fchown calls = %+v, want 1 call (%d:%d)", calls, tc.want.uid, tc.want.gid)
			}
			if calls[0].f != f || calls[0].uid != tc.want.uid || calls[0].gid != tc.want.gid {
				t.Fatalf("fchown call = %+v, want file=%p uid=%d gid=%d", calls[0], f, tc.want.uid, tc.want.gid)
			}
		})
	}
}

func TestOpenProfileFile_ContainerSudoUIDLifecycle(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to verify real fchown and reopen ownership checks")
	}
	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Skipf("user nobody not found: %v", err)
	}
	uid64, err := strconv.ParseUint(nobody.Uid, 10, 32)
	if err != nil {
		t.Fatalf("parse nobody uid %q: %v", nobody.Uid, err)
	}
	gid64, err := strconv.ParseUint(nobody.Gid, 10, 32)
	if err != nil {
		t.Fatalf("parse nobody gid %q: %v", nobody.Gid, err)
	}
	otherUID := uint64(1)
	if uid64 == otherUID {
		otherUID = 2
	}

	dir := t.TempDir()
	p := filepath.Join(dir, "docker-cpu.prof")

	// First run: only SUDO_UID + SUDO_GID (no SUDO_USER), as inside keploy-agent.
	t.Setenv("SUDO_USER", "")
	t.Setenv("SUDO_UID", nobody.Uid)
	t.Setenv("SUDO_GID", nobody.Gid)

	f, err := OpenProfileFile(zap.NewNop(), p)
	if err != nil {
		t.Fatalf("run1 OpenProfileFile: %v", err)
	}
	if _, err := f.WriteString("first-run-profile"); err != nil {
		_ = f.Close()
		t.Fatalf("run1 write: %v", err)
	}
	_ = f.Close()

	st, err := os.Lstat(p)
	if err != nil {
		t.Fatalf("run1 lstat: %v", err)
	}
	if got := st.Mode().Perm(); got != 0o600 {
		t.Fatalf("run1 mode = %#o, want 0600", got)
	}
	sys := st.Sys().(*syscall.Stat_t)
	if sys.Uid != uint32(uid64) || sys.Gid != uint32(gid64) {
		t.Fatalf("run1 owner = %d:%d, want %d:%d", sys.Uid, sys.Gid, uid64, gid64)
	}

	// Second run: reopen existing caller-owned 0600 file cleanly and truncate it.
	f2, err := OpenProfileFile(zap.NewNop(), p)
	if err != nil {
		t.Fatalf("run2 OpenProfileFile on caller-owned file: %v", err)
	}
	if _, err := f2.WriteString("second"); err != nil {
		_ = f2.Close()
		t.Fatalf("run2 write: %v", err)
	}
	_ = f2.Close()

	gotData, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("run2 read: %v", err)
	}
	if string(gotData) != "second" {
		t.Fatalf("run2 content = %q, want %q (truncated)", gotData, "second")
	}

	// Third run: different non-root SUDO_UID must still be refused.
	t.Setenv("SUDO_UID", strconv.FormatUint(otherUID, 10))
	t.Setenv("SUDO_GID", strconv.FormatUint(otherUID, 10))
	if f3, err := OpenProfileFile(zap.NewNop(), p); err == nil {
		_ = f3.Close()
		t.Fatalf("run3 OpenProfileFile succeeded with mismatched SUDO_UID=%d, want refusal", otherUID)
	}
	gotData, err = os.ReadFile(p)
	if err != nil || string(gotData) != "second" {
		t.Fatalf("run3 modified foreign file: got %q (err=%v), want %q", gotData, err, "second")
	}

	// Missing SUDO_GID still hands UID ownership to caller while keeping group.
	pNoGID := filepath.Join(dir, "docker-nogid.prof")
	t.Setenv("SUDO_UID", nobody.Uid)
	t.Setenv("SUDO_GID", "")
	fNoGID, err := OpenProfileFile(zap.NewNop(), pNoGID)
	if err != nil {
		t.Fatalf("no-gid OpenProfileFile: %v", err)
	}
	_ = fNoGID.Close()
	stNoGID, err := os.Lstat(pNoGID)
	if err != nil {
		t.Fatalf("no-gid lstat: %v", err)
	}
	if got := stNoGID.Mode().Perm(); got != 0o600 {
		t.Fatalf("no-gid mode = %#o, want 0600", got)
	}
	sysNoGID := stNoGID.Sys().(*syscall.Stat_t)
	if sysNoGID.Uid != uint32(uid64) {
		t.Fatalf("no-gid owner uid = %d, want %d", sysNoGID.Uid, uid64)
	}

	// SUDO_UID=0 must not hand ownership to anything; stays 0:0 mode 0600.
	pZero := filepath.Join(dir, "docker-zero.prof")
	t.Setenv("SUDO_UID", "0")
	t.Setenv("SUDO_GID", "0")
	fZero, err := OpenProfileFile(zap.NewNop(), pZero)
	if err != nil {
		t.Fatalf("zero-uid OpenProfileFile: %v", err)
	}
	_ = fZero.Close()
	stZero, err := os.Lstat(pZero)
	if err != nil {
		t.Fatalf("zero-uid lstat: %v", err)
	}
	if got := stZero.Mode().Perm(); got != 0o600 {
		t.Fatalf("zero-uid mode = %#o, want 0600", got)
	}
	sysZero := stZero.Sys().(*syscall.Stat_t)
	if sysZero.Uid != 0 || sysZero.Gid != 0 {
		t.Fatalf("zero-uid owner = %d:%d, want 0:0", sysZero.Uid, sysZero.Gid)
	}
}
