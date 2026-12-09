package proxy

import (
	"context"
	"encoding/json"

	namespacepb "go.temporal.io/api/namespace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/temporalio/s2s-proxy/collect"
	"github.com/temporalio/s2s-proxy/config"
)

const (
	namespaceExportModeKey    = "__temporal-export-mode"
	namespaceExportModeHeader = "temporal-namespace-export-modes-bin"
)

// exportModePair is ordered by receiver, then sender, as used in policy readback.
type exportModePair [2]*string

type namespaceExportPolicy struct {
	defaults      config.NamespaceExportModes
	byLocalName   config.NamespaceExportModeOverrides
	remoteToLocal collect.StaticBiMap[string, string]
}

func namespaceExportPolicies(cfg config.ClusterConnConfig, remoteToLocal collect.StaticBiMap[string, string]) (local, remote *namespaceExportPolicy) {
	if cfg.DefaultNamespaceExportModes == nil && len(cfg.NamespaceExportModeOverrides) == 0 {
		return nil, nil
	}
	policy := namespaceExportPolicy{defaults: cfg.DefaultNamespaceExportModes, byLocalName: cfg.NamespaceExportModeOverrides}
	localPolicy := policy
	localPolicy.remoteToLocal = remoteToLocal
	return &localPolicy, &policy
}

func (p *namespaceExportPolicy) resolve(name string) *exportModePair {
	if p == nil || name == "" {
		return nil
	}
	receiver, sender := "remote", "local"
	// The local receiver sees the remote name before translation.
	if p.remoteToLocal != nil {
		receiver, sender = sender, receiver
		if local, mapped := p.remoteToLocal.GetExists(name); mapped {
			name = local
		}
	}
	modes := p.byLocalName[name]
	if modes == nil {
		modes = p.defaults
	}
	if modes == nil {
		return nil
	}
	return &exportModePair{modes[receiver], modes[sender]}
}

func (s *adminServiceProxyServer) planNamespaceExportMode(id string, info *namespacepb.NamespaceInfo) (*exportModePair, error) {
	modes := s.overrides.exportPolicy.resolve(info.GetName())
	if modes != nil && info.GetId() != "" && info.GetId() != id {
		return nil, status.Errorf(codes.Unavailable, "invalid namespace metadata for export mode override on %q", info.GetName())
	}
	return modes, nil
}

func (m *exportModePair) apply(info *namespacepb.NamespaceInfo) {
	if m == nil {
		return
	}
	if receiver := m[0]; receiver == nil {
		delete(info.Data, namespaceExportModeKey)
	} else {
		if info.Data == nil {
			info.Data = make(map[string]string, 1)
		}
		info.Data[namespaceExportModeKey] = *receiver
	}
}

func (m *exportModePair) report(ctx context.Context) error {
	if m == nil || len(metadata.ValueFromIncomingContext(ctx, namespaceExportModeHeader)) == 0 {
		return nil
	}
	payload, _ := json.Marshal(m) // A pair of strings or nulls is always encodable.
	return grpc.SetHeader(ctx, metadata.Pairs(namespaceExportModeHeader, string(payload)))
}
