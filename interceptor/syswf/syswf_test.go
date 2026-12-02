package syswf

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/server/common/primitives"
)

func TestFor(t *testing.T) {
	for name, tc := range map[string]struct {
		info ExecutionInfo
		want Action
		err  bool
	}{
		"ordinary":                  {ExecutionInfo{"ns", "wf"}, SealWhole, false},
		"system namespace":          {ExecutionInfo{primitives.SystemNamespaceID, "wf"}, Skip, false},
		"scheduler":                 {ExecutionInfo{"ns", "temporal-sys-scheduler:s"}, Skip, false},
		"worker deployment":         {ExecutionInfo{"ns", "temporal-sys-worker-deployment:d"}, Skip, false},
		"worker deployment version": {ExecutionInfo{"ns", "temporal-sys-worker-deployment-version:d:b"}, Skip, false},
		"unknown system prefix":     {ExecutionInfo{"ns", "temporal-sys-unknown:x"}, SealWhole, true},
		"no identity":               {ExecutionInfo{}, SealWhole, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := For(tc.info)
			require.Equal(t, tc.err, err != nil)
			if !tc.err {
				require.Equal(t, tc.want, got)
			}
		})
	}
}
