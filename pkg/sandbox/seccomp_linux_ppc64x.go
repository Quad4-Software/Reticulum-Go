// SPDX-License-Identifier: LicenseRef-Reticulum
// Copyright (c) 2024-2026 Quad4.io

//go:build (linux && (ppc64 || ppc64le)) && !tinygo

package sandbox

import (
	"runtime"

	"golang.org/x/sys/unix"
)

func seccompAuditArch() (uint32, bool) {
	switch runtime.GOARCH {
	case "ppc64le":
		return unix.AUDIT_ARCH_PPC64LE, true
	case "ppc64":
		return unix.AUDIT_ARCH_PPC64, true
	default:
		return 0, false
	}
}

// deniedSyscalls blocks high-risk operations while allowing normal Go and mesh I/O.
func deniedSyscalls() []int {
	return []int{
		unix.SYS_PTRACE,
		unix.SYS_MOUNT,
		unix.SYS_UMOUNT2,
		unix.SYS_REBOOT,
		unix.SYS_SWAPON,
		unix.SYS_SWAPOFF,
		unix.SYS_INIT_MODULE,
		unix.SYS_FINIT_MODULE,
		unix.SYS_DELETE_MODULE,
		unix.SYS_KEXEC_LOAD,
		unix.SYS_KEXEC_FILE_LOAD,
		unix.SYS_USERFAULTFD,
		unix.SYS_PERF_EVENT_OPEN,
		unix.SYS_BPF,
		unix.SYS_UNSHARE,
		unix.SYS_SETNS,
		unix.SYS_PIVOT_ROOT,
		unix.SYS_CHROOT,
		unix.SYS_PROCESS_VM_READV,
		unix.SYS_PROCESS_VM_WRITEV,
		unix.SYS_KCMP,
		unix.SYS_PIDFD_GETFD,
		unix.SYS_PROCESS_MADVISE,
		unix.SYS_PROCESS_MRELEASE,
		unix.SYS_OPEN_BY_HANDLE_AT,
		unix.SYS_NAME_TO_HANDLE_AT,
		unix.SYS_OPEN_TREE,
		unix.SYS_MOVE_MOUNT,
		unix.SYS_MOUNT_SETATTR,
		unix.SYS_FSOPEN,
		unix.SYS_FSCONFIG,
		unix.SYS_FSMOUNT,
		unix.SYS_FSPICK,
		unix.SYS_QUOTACTL,
		unix.SYS_QUOTACTL_FD,
		unix.SYS_IO_URING_SETUP,
		unix.SYS_IO_URING_ENTER,
		unix.SYS_IO_URING_REGISTER,
		unix.SYS_IOPL,
		unix.SYS_IOPERM,
		unix.SYS_PERSONALITY,
		unix.SYS_ACCT,
		unix.SYS_CLOCK_SETTIME,
		unix.SYS_SYSLOG,
	}
}
