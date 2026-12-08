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
	info       *namespacepb.NamespaceInfo
	mode       *string
	senderMode *string
}

func (s *adminServiceProxyServer) planNamespaceExportMode(id string, info *namespacepb.NamespaceInfo) (namespaceExportModeRewrite, error) {
	if info.GetName() == "" || (len(s.overrides.NamespaceExportModes) == 0 && s.overrides.DefaultNamespaceExportModes == nil) {
		return namespaceExportModeRewrite{}, nil
	}
	name := info.GetName()
	// The response is still in the serving cluster's naming before the response interceptor.
	if s.overrides.ExportModeRemoteToLocal != nil {
		if local, mapped := s.overrides.ExportModeRemoteToLocal.GetExists(name); mapped {
			name = local
		}
	}
	mode, configured := s.overrides.NamespaceExportModes[name]
	sender := s.overrides.ReverseNamespaceExportModes[name]
	if defaults := s.overrides.DefaultNamespaceExportModes; !configured && defaults != nil {
		mode, sender, configured = defaults[0], defaults[1], true
	}
	if !configured {
		return namespaceExportModeRewrite{}, nil
	}
	if info.GetId() != "" && info.GetId() != id {
		return namespaceExportModeRewrite{}, status.Errorf(codes.Unavailable, "invalid namespace metadata for export mode override on %q", name)
	}
	return namespaceExportModeRewrite{info: info, mode: mode, senderMode: sender}, nil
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

func (r namespaceExportModeRewrite) report(ctx context.Context) error {
	if r.info == nil || len(metadata.ValueFromIncomingContext(ctx, namespaceExportModeHeader)) == 0 {
		return nil
	}
	modes, err := json.Marshal([2]*string{r.mode, r.senderMode})
	if err != nil {
		return err
	}
	return grpc.SetHeader(ctx, metadata.Pairs(namespaceExportModeHeader, string(modes)))
}
