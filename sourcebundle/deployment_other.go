//go:build !unix

package sourcebundle

// Root confinement and handle identity checks precede every read.
const deploymentOpenFlags = 0
