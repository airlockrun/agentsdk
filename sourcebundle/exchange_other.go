//go:build !linux && !darwin && !windows

package sourcebundle

func platformFileOps() sourceFileOps { return sourceFileOps{} }
