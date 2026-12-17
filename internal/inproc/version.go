package inproc

import (
	"sync/atomic"
	_ "unsafe" // for go:linkname

	_ "k8s.io/component-base/version" // the variable below belongs to it

	"github.com/itdrills/kubedrill/internal/sim"
)

// clientVersion is the version kubectl reports. Release builds of kubectl set
// it with linker flags; here it is set at run time, so that tests and all
// builds of KubeDrill agree.
//
//go:linkname clientVersion k8s.io/component-base/version.dynamicGitVersion
var clientVersion atomic.Value

func init() { clientVersion.Store(sim.KubernetesVersion) }
