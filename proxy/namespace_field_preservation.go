package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	namespacepb "go.temporal.io/api/namespace/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/server/common/primitives"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/temporalio/s2s-proxy/config"
)

const (
	namespacePreservationReadTimeout = 3 * time.Second
	namespacePreservationReadLimit   = 8
)

type namespaceFieldPreserver struct {
	fields   config.NamespaceFields
	receiver namespaceDescriber
}

// A successful lookup with nil info represents a receiver-reported absence.
type namespaceReceiverRecord struct {
	info *namespacepb.NamespaceInfo
}

func newNamespaceFieldPreserver(fields config.NamespaceFields, receiver grpc.ClientConnInterface) *namespaceFieldPreserver {
	if !fields.Description && len(fields.DataKeys) == 0 {
		return nil
	}
	return &namespaceFieldPreserver{fields: fields, receiver: workflowservice.NewWorkflowServiceClient(receiver)}
}

func validateNamespaceFieldSnapshot(id string, info *namespacepb.NamespaceInfo) error {
	if id == "" || info.GetName() == "" {
		return status.Errorf(codes.Unavailable, "namespace snapshot is missing its UUID or name (UUID %q)", id)
	}
	if _, err := primitives.ValidateUUID(id); err != nil {
		return status.Errorf(codes.Unavailable, "namespace snapshot has invalid UUID %q", id)
	}
	if snapshotID := info.GetId(); snapshotID != "" && snapshotID != id {
		return status.Errorf(codes.Unavailable, "namespace snapshot UUID %q does not match expected UUID %q", snapshotID, id)
	}
	return nil
}

func sameNamespaceUUID(requested, reported string) bool {
	if requested == reported {
		return true
	}
	requestedID, requestErr := primitives.ParseUUID(requested)
	reportedID, reportErr := primitives.ParseUUID(reported)
	return requestErr == nil && reportErr == nil && bytes.Equal(requestedID, reportedID)
}

func (p *namespaceFieldPreserver) readReceiver(ctx context.Context, id string) (*namespacepb.NamespaceInfo, error) {
	// Use only the destination connection's credentials for this new call.
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs(DCRedirectionContextHeaderName, "false"))
	resp, err := p.receiver.DescribeNamespace(ctx, &workflowservice.DescribeNamespaceRequest{Id: id})
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, fmt.Errorf("read receiver namespace %q: %w", id, status.FromContextError(contextErr).Err())
	}
	if err != nil {
		if missing, ok := errors.AsType[*serviceerror.NamespaceNotFound](asServiceError(err)); ok && missing.Namespace == id {
			return nil, nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			err = status.FromContextError(err).Err()
		}
		if code := status.Code(err); code == codes.NotFound || code == codes.Unknown {
			return nil, status.Errorf(codes.Unavailable, "read receiver namespace %q: %v", id, err)
		}
		return nil, fmt.Errorf("read receiver namespace %q: %w", id, err)
	}
	info := resp.GetNamespaceInfo()
	if info.GetId() == "" || info.GetName() == "" {
		return nil, status.Errorf(codes.Unavailable, "read receiver namespace %q: incomplete namespace record", id)
	}
	if info.GetId() != id {
		return nil, status.Errorf(codes.Unavailable, "read receiver namespace %q: got UUID %q", id, info.GetId())
	}
	return info, nil
}

func (p *namespaceFieldPreserver) readReceiverBatch(ctx context.Context, records map[string]*namespaceReceiverRecord) error {
	if len(records) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, namespacePreservationReadTimeout)
	defer cancel()
	group, readCtx := errgroup.WithContext(ctx)
	group.SetLimit(namespacePreservationReadLimit)
	for id, record := range records {
		if readCtx.Err() != nil {
			break
		}
		group.Go(func() error {
			if err := readCtx.Err(); err != nil {
				return status.FromContextError(err).Err()
			}
			info, err := p.readReceiver(readCtx, id)
			record.info = info
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	return status.FromContextError(ctx.Err()).Err()
}

func (p *namespaceFieldPreserver) apply(incoming, receiver *namespacepb.NamespaceInfo) {
	if p.fields.Description {
		incoming.Description = receiver.GetDescription()
	}
	for _, key := range p.fields.DataKeys {
		value, present := receiver.GetData()[key]
		if !present {
			delete(incoming.Data, key)
			continue
		}
		if incoming.Data == nil {
			incoming.Data = make(map[string]string)
		}
		incoming.Data[key] = value
	}
}
