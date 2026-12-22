package sourcebundle

import "golang.org/x/sys/unix"

func platformFileOps() sourceFileOps { return sourceFileOps{exchange: exchangePolicyAt} }

func exchangePolicyAt(from int, pending string, to int, destination string) error {
	return unix.Renameat2(from, pending, to, destination, unix.RENAME_EXCHANGE)
}
