//go:build unix

package sourcebundle

import "golang.org/x/sys/unix"

const deploymentOpenFlags = unix.O_NOFOLLOW | unix.O_NONBLOCK
