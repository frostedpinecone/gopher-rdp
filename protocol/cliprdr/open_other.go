//go:build !unix

package cliprdr

// fileOpenFlags leaves identity checks to Lstat and the open handle.
const fileOpenFlags = 0
