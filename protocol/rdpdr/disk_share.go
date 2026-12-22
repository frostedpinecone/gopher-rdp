package rdpdr

import (
	"io/fs"
	"os"
)

// Values of a create request's SharedAccess (MS-SMB2 2.2.13): what others
// may do with the file while it is open.
const (
	fileShareRead   uint32 = 0x00000001
	fileShareWrite  uint32 = 0x00000002
	fileShareDelete uint32 = 0x00000004
)

// Bits of a create request's DesiredAccess (MS-SMB2 2.2.13.1) that ask for a
// file's data or its deletion. MAXIMUM_ALLOWED and GENERIC_ALL ask for both.
const (
	accessRead   uint32 = 0x00000001 | 0x00000020 | 0x20000000 | 0x80000000 | accessAll // READ_DATA, EXECUTE, GENERIC_EXECUTE and GENERIC_READ
	accessWrite  uint32 = 0x00000002 | 0x00000004 | 0x40000000 | accessAll              // WRITE_DATA, APPEND_DATA and GENERIC_WRITE
	accessDelete uint32 = 0x00010000 | accessAll                                        // DELETE
	accessAll    uint32 = 0x02000000 | 0x10000000                                       // MAXIMUM_ALLOWED and GENERIC_ALL
)

// shareClaim is an open file's part in the sharing check (MS-FSA
// 2.1.5.1.2.2). Both fields are sets of the FILE_SHARE_* values.
type shareClaim struct {
	uses   uint32 // what the open does with the file
	allows uint32 // what it lets other opens do
}

// claim returns the request's sharing claim. exists reports whether the
// request opens an existing file, which some dispositions empty or replace.
// On a read-only drive nothing but reading is granted, and like a file
// system the drive does not let a reader there keep others from reading.
func (cr *createRequest) claim(exists, readOnly bool) shareClaim {
	c := shareClaim{allows: cr.sharedAccess}
	if cr.desiredAccess&accessRead != 0 {
		c.uses |= fileShareRead
	}
	if readOnly {
		c.allows |= fileShareRead
		return c
	}
	overwrites := exists && (cr.disposition == FileOverwrite || cr.disposition == FileOverwriteIf)
	if cr.desiredAccess&accessWrite != 0 || overwrites {
		c.uses |= fileShareWrite
	}
	replaces := exists && cr.disposition == FileSupersede
	if cr.desiredAccess&accessDelete != 0 || cr.options&FileDeleteOnClose != 0 || replaces {
		c.uses |= fileShareDelete
	}
	return c
}

// conflicts reports whether two opens of one file exclude each other: each
// must allow what the other does. An open that neither reads, writes nor
// deletes, such as one for the file's attributes, conflicts with none.
func (c shareClaim) conflicts(other shareClaim) bool {
	return c.uses != 0 && other.uses != 0 && (c.uses&^other.allows != 0 || other.uses&^c.allows != 0)
}

// inUse reports whether the claim conflicts with an open handle to file,
// which goes by the file's identity and so also finds it by another name.
func (d *DiskDevice) inUse(file fs.FileInfo, claim shareClaim) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, of := range d.files {
		if claim.conflicts(of.claim) && os.SameFile(of.id, file) {
			return true
		}
	}
	return false
}
