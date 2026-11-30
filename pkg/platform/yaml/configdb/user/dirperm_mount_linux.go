//go:build linux

package user

import "golang.org/x/sys/unix"

// sameMount reports whether the open descriptors pfd and cfd are on the same
// mount, so a same-filesystem bind mount (whose st_dev equals its parent's)
// is told apart. It reads the mount id with statx(STATX_MNT_ID) (Linux 5.8+)
// and, on older kernels, name_to_handle_at; when neither gives one it refuses.
func sameMount(pfd, cfd int) bool {
	p, pok := mountID(pfd)
	c, cok := mountID(cfd)
	return pok && cok && p == c
}

func mountID(fd int) (uint64, bool) {
	var st unix.Statx_t
	if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st); err == nil && st.Mask&unix.STATX_MNT_ID != 0 {
		return st.Mnt_id, true
	}
	if _, id, err := unix.NameToHandleAt(fd, "", unix.AT_EMPTY_PATH); err == nil && id >= 0 {
		return uint64(id), true
	}
	return 0, false
}
