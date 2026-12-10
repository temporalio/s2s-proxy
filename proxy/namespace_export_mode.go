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

type namespaceExportModeRewrite struct {
	receiver *string
	sender   *string
}

type namespaceExportPolicy struct {
	defaults        config.NamespaceExportModes
	byLocalName     config.NamespaceExportModeOverrides
	receiverIsLocal bool
	remoteToLocal   collect.StaticBiMap[string, string]
}

func namespaceExportPolicies(
	cfg config.ClusterConnConfig, remoteToLocal collect.StaticBiMap[string, string],
) (localReceiver, remoteReceiver *namespaceExportPolicy) {
	if cfg.DefaultNamespaceExportModes == nil && len(cfg.NamespaceExportModeOverrides) == 0 {
		return nil, nil
	}
	policy := namespaceExportPolicy{defaults: cfg.DefaultNamespaceExportModes, byLocalName: cfg.NamespaceExportModeOverrides}
	localPolicy := policy
	localPolicy.receiverIsLocal = true
	localPolicy.remoteToLocal = remoteToLocal
	return &localPolicy, &policy
}

func (p *namespaceExportPolicy) resolve(senderNamespaceName string) *namespaceExportModeRewrite {
	if p == nil {
		return nil
	}
	// The local receiver sees the remote name before translation.
	localNamespaceName := senderNamespaceName
	if p.remoteToLocal != nil {
		if local, mapped := p.remoteToLocal.GetExists(senderNamespaceName); mapped {
			localNamespaceName = local
		}
	}
	modes := p.byLocalName[localNamespaceName]
	if modes == nil {
		modes = p.defaults
	}
	if modes == nil {
		return nil
	}
	if p.receiverIsLocal {
		return &namespaceExportModeRewrite{receiver: modes["local"], sender: modes["remote"]}
	}
	return &namespaceExportModeRewrite{receiver: modes["remote"], sender: modes["local"]}
}

func (s *adminServiceProxyServer) planNamespaceExportMode(expectedID string, info *namespacepb.NamespaceInfo) (*namespaceExportModeRewrite, error) {
	policy := s.overrides.namespaceExportPolicy
	if policy == nil {
		return nil, nil
	}
	name := info.GetName()
	if name == "" {
		return nil, status.Errorf(codes.Unavailable, "cannot resolve export mode for UUID %q because the namespace name is missing", expectedID)
	}
	rewrite := policy.resolve(name)
	if snapshotID := info.GetId(); rewrite != nil && snapshotID != "" && snapshotID != expectedID {
		return nil, status.Errorf(codes.Unavailable, "namespace %q export mode expected namespace UUID %q, got %q", name, expectedID, snapshotID)
	}
	return rewrite, nil
}

func (m *namespaceExportModeRewrite) apply(info *namespacepb.NamespaceInfo) {
	if m == nil {
		return
	}
	if m.receiver == nil {
		delete(info.Data, namespaceExportModeKey)
	} else {
		if info.Data == nil {
			info.Data = make(map[string]string, 1)
		}
		info.Data[namespaceExportModeKey] = *m.receiver
	}
}

func (m *namespaceExportModeRewrite) report(ctx context.Context) error {
	if m == nil || len(metadata.ValueFromIncomingContext(ctx, namespaceExportModeHeader)) == 0 {
		return nil
	}
	payload, _ := json.Marshal([2]*string{m.receiver, m.sender}) // Strings and nulls are always encodable.
	return grpc.SetHeader(ctx, metadata.Pairs(namespaceExportModeHeader, string(payload)))
}
