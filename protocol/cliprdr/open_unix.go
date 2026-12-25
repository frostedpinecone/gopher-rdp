//go:build unix

package cliprdr

import "syscall"

// fileOpenFlags prevents a link or FIFO substituted after Lstat from
// redirecting or indefinitely blocking the approval worker.
const fileOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
