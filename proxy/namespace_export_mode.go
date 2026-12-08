package proxy

import (
	"context"
	"encoding/json"

	namespacepb "go.temporal.io/api/namespace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	namespaceExportModeKey    = "__temporal-export-mode"
	namespaceExportModeHeader = "temporal-namespace-export-modes-bin"
)

type namespaceExportModeRewrite struct {
	info *namespacepb.NamespaceInfo
	mode *string
}

func (s *adminServiceProxyServer) planNamespaceExportMode(id string, info *namespacepb.NamespaceInfo) (namespaceExportModeRewrite, error) {
	mode, configured := s.overrides.NamespaceExportModes[id]
	if !configured {
		return namespaceExportModeRewrite{}, nil
	}
	if info == nil || (info.GetId() != "" && info.GetId() != id) {
		return namespaceExportModeRewrite{}, status.Errorf(codes.Unavailable, "invalid namespace metadata for export mode override on %q", id)
	}
	return namespaceExportModeRewrite{info: info, mode: mode}, nil
}

func (r namespaceExportModeRewrite) apply() {
	if r.info == nil {
		return
	}
	if r.mode == nil {
		delete(r.info.Data, namespaceExportModeKey)
		return
	}
	if r.info.Data == nil {
		r.info.Data = make(map[string]string, 1)
	}
	r.info.Data[namespaceExportModeKey] = *r.mode
}

func (s *adminServiceProxyServer) reportNamespaceExportModes(ctx context.Context, id string) error {
	if len(metadata.ValueFromIncomingContext(ctx, namespaceExportModeHeader)) == 0 {
		return nil
	}
	receiver, configured := s.overrides.NamespaceExportModes[id]
	if !configured {
		return nil
	}
	sender := s.overrides.ReverseNamespaceExportModes[id]
	modes, err := json.Marshal([2]*string{receiver, sender})
	if err != nil {
		return err
	}
	return grpc.SetHeader(ctx, metadata.Pairs(namespaceExportModeHeader, string(modes)))
}
