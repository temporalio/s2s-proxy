package proxy

import (
	"context"

	namespacepb "go.temporal.io/api/namespace/v1"
	replicationpb "go.temporal.io/api/replication/v1"
	"go.temporal.io/api/workflowservice/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const namespaceExportModeKey = "__temporal-export-mode"

type namespaceExportMode struct {
	value   string
	present bool
}

type namespaceExportModeRewrite struct {
	info *namespacepb.NamespaceInfo
	mode namespaceExportMode
}

func (s *adminServiceProxyServer) planNamespaceExportMode(
	ctx context.Context,
	id string,
	info *namespacepb.NamespaceInfo,
	replicationConfig *replicationpb.NamespaceReplicationConfig,
	modes map[string]namespaceExportMode,
) (namespaceExportModeRewrite, error) {
	if s.overrides.exportModeReceiver == nil || len(replicationConfig.GetClusters()) < 2 {
		return namespaceExportModeRewrite{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, namespaceLookupTimeout)
	defer cancel()

	pair, err := s.loadClusterPair(ctx)
	if err != nil {
		return namespaceExportModeRewrite{}, status.Errorf(codes.Unavailable, "resolve clusters for namespace export mode preservation: %v", err)
	}
	var hasSource, hasTarget bool
	for _, cluster := range replicationConfig.GetClusters() {
		hasSource = hasSource || cluster.GetClusterName() == pair.source.name
		hasTarget = hasTarget || cluster.GetClusterName() == pair.target.name
	}
	if !hasSource || !hasTarget {
		return namespaceExportModeRewrite{}, nil
	}
	if id == "" || info == nil || (info.GetId() != "" && info.GetId() != id) {
		return namespaceExportModeRewrite{}, status.Errorf(codes.Unavailable, "invalid namespace metadata for export mode preservation on %q", id)
	}

	mode, ok := modes[id]
	if !ok {
		mode, err = s.receiveNamespaceExportMode(ctx, id)
		if err != nil {
			return namespaceExportModeRewrite{}, err
		}
		if modes != nil {
			modes[id] = mode
		}
	}

	return namespaceExportModeRewrite{info: info, mode: mode}, nil
}

func (s *adminServiceProxyServer) receiveNamespaceExportMode(ctx context.Context, id string) (namespaceExportMode, error) {
	// Read the receiving cluster's own value, including during handover.
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(DCRedirectionContextHeaderName, "false"))
	resp, err := s.overrides.exportModeReceiver.DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Id: id})
	if namespaceMissing(err) {
		return namespaceExportMode{}, nil
	}
	if err != nil {
		return namespaceExportMode{}, status.Errorf(codes.Unavailable, "read receiver export mode for namespace %q: %v", id, err)
	}
	if resp.GetNamespaceInfo().GetId() != id {
		return namespaceExportMode{}, status.Errorf(codes.Unavailable, "receiver namespace ID does not match %q", id)
	}
	value, present := resp.GetNamespaceInfo().GetData()[namespaceExportModeKey]
	return namespaceExportMode{value: value, present: present}, nil
}

func (r namespaceExportModeRewrite) apply() {
	if r.info == nil {
		return
	}
	if !r.mode.present {
		delete(r.info.Data, namespaceExportModeKey)
		return
	}
	if r.info.Data == nil {
		r.info.Data = make(map[string]string, 1)
	}
	r.info.Data[namespaceExportModeKey] = r.mode.value
}
