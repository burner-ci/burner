// Package disk says how much room a disk has left: an instance isn't made
// when the disk it goes on is too full for it (section 6).
package disk

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// GB is a gigabyte, as the settings count.
const GB = 1 << 30

// Free is the room left to this user on the disk that holds path, in bytes.
func Free(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("asking how full the disk of %s is: %w", path, err)
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// Words is a size for people: 12.3 GB, or 45 MB below a gigabyte.
func Words(bytes uint64) string {
	if bytes < GB {
		return fmt.Sprintf("%d MB", bytes>>20)
	}
	return fmt.Sprintf("%.1f GB", float64(bytes)/GB)
}
