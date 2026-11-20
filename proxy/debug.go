package proxy

import (
	"encoding/json"
	"net/http"
	"sort"
	"time"

	"go.temporal.io/server/client/history"
	"go.temporal.io/server/common/log"
	"go.temporal.io/server/common/log/tag"

	"github.com/temporalio/s2s-proxy/transport/grpcutil"
	"github.com/temporalio/s2s-proxy/transport/mux"
	"github.com/temporalio/s2s-proxy/transport/mux/session"
)

// HandleDebugInfo is the HTTP handler for the proxy debug endpoint.
// It returns JSON-encoded debug information including active streams, shard distribution,
// channel states, and mux connection details.

type (

	// ProxyIDEntry is a preview of a ring buffer entry
	ProxyIDEntry struct {
		ProxyID     int64  `json:"proxy_id"`
		SourceShard string `json:"source_shard"`
		SourceTask  int64  `json:"source_task"`
	}

	// SenderDebugInfo captures proxy-stream-sender internals for debugging
	SenderDebugInfo struct {
		RingStartProxyID      int64            `json:"ring_start_proxy_id"`
		RingSize              int              `json:"ring_size"`
		RingMaxSize           int              `json:"ring_max_size"`
		RingCapacity          int              `json:"ring_capacity"`
		RingHead              int              `json:"ring_head"`
		NextProxyTaskID       int64            `json:"next_proxy_task_id"`
		PrevAckBySource       map[string]int64 `json:"prev_ack_by_source"`
		LastHighBySource      map[string]int64 `json:"last_high_by_source"`
		LastProxyHighBySource map[string]int64 `json:"last_proxy_high_by_source"`
		EntriesPreview        []ProxyIDEntry   `json:"entries_preview"`
	}

	// ReceiverDebugInfo captures proxy-stream-receiver ack aggregation state
	ReceiverDebugInfo struct {
		AckByTarget               map[string]int64 `json:"ack_by_target"`
		LastAggregatedMin         int64            `json:"last_aggregated_min"`
		LastExclusiveHighOriginal int64            `json:"last_exclusive_high_original"`
	}

	// StreamInfo represents information about an active gRPC stream
	StreamInfo struct {
		ID                         string             `json:"id"`
		Method                     string             `json:"method"`
		Direction                  string             `json:"direction"`
		Role                       string             `json:"role"`
		ClientShard                string             `json:"client_shard"`
		ServerShard                string             `json:"server_shard"`
		StartTime                  time.Time          `json:"start_time"`
		LastSeen                   time.Time          `json:"last_seen"`
		TotalDuration              string             `json:"total_duration"`
		IdleDuration               string             `json:"idle_duration"`
		LastSyncWatermark          *int64             `json:"last_sync_watermark"`
		LastSyncWatermarkTime      *time.Time         `json:"last_sync_watermark_time"`
		LastExclusiveHighWatermark *int64             `json:"last_exclusive_high_watermark"`
		LastTaskIDs                []int64            `json:"last_task_ids"`
		SenderDebug                *SenderDebugInfo   `json:"sender_debug"`
		ReceiverDebug              *ReceiverDebugInfo `json:"receiver_debug"`
	}

	// ShardDebugInfo contains debug information about shard distribution
	ShardDebugInfo struct {
		Enabled           bool                              `json:"enabled"`
		NodeName          string                            `json:"node_name"`
		LocalShards       map[string]history.ClusterShardID `json:"local_shards"` // key: "clusterID:shardID"
		LocalShardCount   int                               `json:"local_shard_count"`
		ClusterNodes      []string                          `json:"cluster_nodes"`
		ClusterSize       int                               `json:"cluster_size"`
		RemoteShards      map[string]string                 `json:"remote_shards"`       // shard_id -> node_name
		RemoteShardCounts map[string]int                    `json:"remote_shard_counts"` // node_name -> shard_count
	}

	// ChannelDebugInfo holds debug information about channels
	ChannelDebugInfo struct {
		RemoteSendChannels map[string]int `json:"remote_send_channels"` // shard ID -> buffer size
		LocalAckChannels   map[string]int `json:"local_ack_channels"`   // shard ID -> buffer size
		TotalSendChannels  int            `json:"total_send_channels"`
		TotalAckChannels   int            `json:"total_ack_channels"`
	}

	// MuxConnectionInfo holds debug information about a mux connection
	MuxConnectionInfo struct {
		ID         string `json:"id"`
		Pool       string `json:"pool"`
		LocalAddr  string `json:"local_addr"`
		RemoteAddr string `json:"remote_addr"`
		State      string `json:"state"`
		IsClosed   bool   `json:"is_closed"`
	}

	// MuxPoolDebugInfo describes one traffic pool in the debug response.
	MuxPoolDebugInfo struct {
		Target    int `json:"target"`
		Assigned  int `json:"assigned"`
		Connected int `json:"connected"`
	}

	// MuxConnectionsDebugInfo holds debug information about mux connections for a cluster connection
	MuxConnectionsDebugInfo struct {
		ConnectionName  string                      `json:"connection_name"`
		Direction       string                      `json:"direction"`
		Address         string                      `json:"address"`
		Connections     []MuxConnectionInfo         `json:"connections"`
		ConnectionCount int                         `json:"connection_count"`
		Pools           map[string]MuxPoolDebugInfo `json:"pools,omitempty"`
	}

	DebugResponse struct {
		Timestamp      time.Time                 `json:"timestamp"`
		ActiveStreams  []StreamInfo              `json:"active_streams"`
		StreamCount    int                       `json:"stream_count"`
		ShardInfos     []ShardDebugInfo          `json:"shard_infos"`
		ChannelInfos   []ChannelDebugInfo        `json:"channel_infos"`
		MuxConnections []MuxConnectionsDebugInfo `json:"mux_connections"`
	}
)

func HandleDebugInfo(w http.ResponseWriter, r *http.Request, proxyInstance *Proxy, logger log.Logger) {
	w.Header().Set("Content-Type", "application/json")

	var activeStreams []StreamInfo
	var streamCount int
	var shardInfos []ShardDebugInfo
	var channelInfos []ChannelDebugInfo
	var muxConnections []MuxConnectionsDebugInfo

	// Get active streams information
	streamTracker := GetGlobalStreamTracker()
	activeStreams = streamTracker.GetActiveStreams()
	streamCount = streamTracker.GetStreamCount()
	for _, clusterConnection := range proxyInstance.clusterConnections {
		if clusterConnection.shardManager != nil {
			shardInfos = append(shardInfos, clusterConnection.shardManager.GetShardInfos()...)
			channelInfos = append(channelInfos, clusterConnection.shardManager.GetChannelInfo())
		}

		// Collect mux connection info from inbound and outbound servers
		muxConnections = append(muxConnections, getMuxConnectionsInfo(clusterConnection.inboundServer, clusterConnection.outboundClient.conn, "outbound")...)
		muxConnections = append(muxConnections, getMuxConnectionsInfo(clusterConnection.outboundServer, clusterConnection.inboundClient.conn, "inbound")...)
	}

	response := DebugResponse{
		Timestamp:      time.Now(),
		ActiveStreams:  activeStreams,
		StreamCount:    streamCount,
		ShardInfos:     shardInfos,
		ChannelInfos:   channelInfos,
		MuxConnections: muxConnections,
	}

	if err := json.NewEncoder(w).Encode(response); err != nil {
		logger.Error("Failed to encode debug response", tag.Error(err))
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

func getMuxConnectionsInfo(server contextAwareServer, client closableClientConn, direction string) []MuxConnectionsDebugInfo {
	muxMgr, ok := server.(mux.MultiMuxManager)
	if !ok {
		return nil
	}

	connections := muxMgr.GetMuxConnections()

	var connInfos []MuxConnectionInfo
	assignments := map[string]grpcutil.MuxPool{}
	poolDebug := map[string]MuxPoolDebugInfo{}
	if pooled, ok := client.(interface {
		Snapshot() grpcutil.MuxPoolSnapshot
	}); ok {
		snapshot := pooled.Snapshot()
		assignments = snapshot.Assignments
		poolDebug[string(grpcutil.MuxPoolGeneral)] = muxPoolDebugInfo(snapshot.General)
		poolDebug[string(grpcutil.MuxPoolReplication)] = muxPoolDebugInfo(snapshot.Replication)
	}
	for id, muxSession := range connections {
		localAddr, remoteAddr := muxSession.GetConnectionInfo()
		state := muxSession.State()
		stateStr := mux.SessionStateName(state)
		pool := assignments[id]
		if status, ok := poolDebug[string(pool)]; ok && !muxSession.IsClosed() && state != nil && state.State == session.Connected {
			status.Connected++
			poolDebug[string(pool)] = status
		}

		localAddrStr := ""
		if localAddr != nil {
			localAddrStr = localAddr.String()
		}
		remoteAddrStr := ""
		if remoteAddr != nil {
			remoteAddrStr = remoteAddr.String()
		}

		connInfos = append(connInfos, MuxConnectionInfo{
			ID:         id,
			Pool:       string(pool),
			LocalAddr:  localAddrStr,
			RemoteAddr: remoteAddrStr,
			State:      stateStr,
			IsClosed:   muxSession.IsClosed(),
		})
	}
	sort.Slice(connInfos, func(i int, j int) bool { return connInfos[i].ID < connInfos[j].ID })

	return []MuxConnectionsDebugInfo{
		{
			ConnectionName:  muxMgr.Name(),
			Direction:       direction,
			Address:         muxMgr.Address(),
			Connections:     connInfos,
			ConnectionCount: len(connInfos),
			Pools:           poolDebug,
		},
	}
}

func muxPoolDebugInfo(status grpcutil.MuxPoolStatus) MuxPoolDebugInfo {
	return MuxPoolDebugInfo{Target: status.Target, Assigned: status.Assigned}
}
