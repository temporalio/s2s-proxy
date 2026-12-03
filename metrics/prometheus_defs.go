package metrics

import (
	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

var (
	// This file is structured by package first, then by file.
	// So /proxy/health_check.go, /proxy/proxy.go, and then /transport/mux_connection_manager.go

	// /proxy/adminservice.go

	AdminServiceStreamsActive      = DefaultGaugeVec("admin_service_streams_active", "Number of admin service streams open", "direction")
	AdminServiceStreamDuration     = DefaultHistogramVec("admin_service_stream_duration", "The length of time each stream was open", "direction")
	AdminServiceStreamsOpenedCount = DefaultCounterVec("admin_service_streams_opened_count", "Number of streams opened", "direction")
	AdminServiceStreamsClosedCount = DefaultCounterVec("admin_service_streams_closed_count", "Number of streams closed", "direction")
	AdminServiceStreamReqCount     = DefaultCounterVec("admin_service_stream_request_count", "Number of messages received", "direction")
	AdminServiceStreamRespCount    = DefaultCounterVec("admin_service_stream_response_count", "Number of messages received", "direction")
	// AdminServiceStreamTerminatedCount labels are direction (inbound/outbound) and terminated_by (source/target)
	AdminServiceStreamTerminatedCount = DefaultCounterVec("admin_service_stream_terminated_count", "Stream was terminated by remote server", "direction", "terminated_by")

	// /proxy/health_check.go

	LBHealthSuccessCount = DefaultCounterVec("health_check_success", "Indicates whether the proxy reported healthy to the LB", "direction")
	LBHealthCheckCount   = DefaultCounterVec("health_check_success_count", "Emitted every health check", "direction")

	// /proxy/proxy.go

	GRPCServerMetrics = GetStandardGRPCInterceptor("direction")
	NewProxyCount     = DefaultCounter("proxy_start_count", "Emitted once on Go process start")

	// /proxy/cluster_connection.go

	GRPCServerStarted = DefaultCounterVec("grpc_server_started", "Emits when the grpc server is started", "service_name")
	GRPCServerStopped = DefaultCounterVec("grpc_server_stopped", "Emits when the grpc server is stopped", "service_name", "error")

	GRPCOutboundClientMetrics   = GetStandardGRPCClientInterceptor("outbound")
	GRPCInboundClientMetrics    = GetStandardGRPCClientInterceptor("inbound")
	GRPCIntraProxyClientMetrics = GetStandardGRPCClientInterceptor("intra_proxy")
	GRPCClientTimeToOutHeader   = BucketedHistogramVec(
		"grpc_client_time_to_out_header_seconds",
		"Time from starting a client RPC until outbound headers are emitted or the RPC ends first",
		[]float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		"direction", "pool", "grpc_type", "grpc_service", "grpc_method", "outcome",
	)
	GRPCClientTransportWaiting = DefaultGaugeVec(
		"grpc_client_transport_waiting",
		"Client RPC attempts that have started but have not emitted outbound headers",
		"direction", "pool",
	)

	// /encryption/extension

	GRPCExtensionClientMetrics = GetStandardGRPCClientInterceptor("extension")

	// /transport/mux

	// Every yamux session has these available, so let's use them in the prometheus tags so we can clearly see each connection
	muxSessionLabels = []string{"local_addr", "remote_addr", "mode", "config_name"}
	MuxSessionOpen   = DefaultGaugeVec("mux_connection_active", "Yes/no gauge displaying whether yamux server is connected",
		muxSessionLabels...)
	MuxStreamsActive = DefaultGaugeVec("mux_streams_active", "Immediate count of the current streams open",
		muxSessionLabels...)
	MuxObserverReportCount = DefaultCounterVec("mux_observer_report_count", "Number of observer executions",
		muxSessionLabels...)
	MuxSessionPingError = DefaultCounterVec("mux_observer_session_ping_error", "Failed ping count",
		muxSessionLabels...)
	MuxSessionPingLatency = DefaultCounterVec("mux_observer_session_ping_latency", "Ping latency for the active session",
		muxSessionLabels...)
	MuxSessionPingSuccess = DefaultCounterVec("mux_observer_session_ping_success", "Ping successes for the active session",
		muxSessionLabels...)

	// Mux Manager
	muxManagerLabels        = []string{"addr", "mode", "config_name"}
	MuxErrors               = DefaultCounterVec("mux_errors", "Number of errors observed from mux", append(muxManagerLabels, "error")...)
	MuxConnectionEstablish  = DefaultCounterVec("mux_connection_establish", "Number of times mux has established", muxManagerLabels...)
	MuxServerDisconnected   = DefaultCounterVec("mux_server_disconnected", "Mux server disconnected", muxManagerLabels...)
	NumMuxesActive          = DefaultGaugeVec("num_muxes_active", "Host-local number of active muxes for config", muxManagerLabels...)
	MuxPoolSessionsTarget   = DefaultGaugeVec("mux_pool_sessions_target", "Configured number of mux sessions for a traffic pool", "config_name", "direction", "pool")
	MuxPoolSessionsAssigned = DefaultGaugeVec("mux_pool_sessions_assigned", "Mux sessions assigned to a traffic pool", "config_name", "direction", "pool")

	// Connection provider
	ReceiverError    = DefaultCounterVec("receiver_error", "Number of errors observed from connection receiver", append(muxManagerLabels, "error")...)
	EstablisherError = DefaultCounterVec("establisher_error", "Number of errors observed from connection establisher", muxManagerLabels...)

	// Encryption
	EncryptionKEKOps               = DefaultCounterVec("enc_kek_ops_total", "Total KEK operations (DEK wrap/unwrap), labeled by provider, operation, and result", "provider", "operation", "result")
	EncryptionKEKOpDur             = DefaultHistogramVec("enc_kek_op_duration_secs", "Duration of KEK operations in seconds, labeled by provider and operation", "provider", "operation")
	EncryptionDEKCacheHits         = DefaultCounterVec("enc_dek_cache_hits_total", "Total DEK cache hits").WithLabelValues()
	EncryptionDEKCacheMisses       = DefaultCounterVec("enc_dek_cache_misses_total", "Total DEK cache misses").WithLabelValues()
	EncryptionDEKCacheSize         = DefaultGauge("enc_dek_cache_size", "Current number of entries in the DEK cache")
	EncryptionDEKOps               = DefaultCounterVec("enc_dek_ops_total", "Total DEK operations (payload encrypt/decrypt), labeled by operation and result", "operation", "result")
	EncryptionDEKOpDur             = BucketedHistogramVec("enc_dek_op_duration_secs", "Duration of the AES-256-GCM step alone in seconds, excluding any KEK wrap or unwrap, labeled by operation", prometheus.ExponentialBuckets(0.00001, 4, 7), "operation")
	EncryptionDEKRotations         = DefaultCounterVec("enc_dek_rotations_total", "Total DEK rotations, labeled by reason", "reason")
	EncryptionUnboundOpens         = DefaultCounterVec("enc_unbound_opens_total", "Total sealed payloads handed to decrypt with no namespace binding, whatever the outcome, labeled by local namespace", "namespace")
	EncryptionNamespaceMismatches  = DefaultCounterVec("enc_namespace_mismatches_total", "Total sealed payloads handed to decrypt bound to a namespace other than the expected one, whatever the outcome, labeled by local namespace", "namespace")
	EncryptionUnresolvedNamespaces = DefaultCounterVec("enc_unresolved_namespaces_total", "Total admin payloads whose namespace ID did not resolve, failed under the strict namespace binding and otherwise bound to the replication key, labeled by namespace ID", "namespace_id")
	EncryptionOpaquePassed         = DefaultCounterVec("enc_opaque_passthrough_total", "Total opaque fields sent to the peer unsealed because allowOpaquePlaintext is set, labeled by kind", "kind")
	EncryptionOpaqueRejected       = DefaultCounterVec("enc_opaque_rejected_total", "Total admin messages refused because they carried opaque data that cannot be sealed, labeled by kind", "kind")
	EncryptionAdminVisitFailures   = DefaultCounterVec("enc_admin_visit_failures_total", "Total admin calls and streams failed because a message could not be sealed or opened, whatever the cause, labeled by method", "method")
	EncryptionSystemPassed         = DefaultCounterVec("enc_system_payloads_passthrough_total", "Total payloads of Temporal system workflow runs sent to the peer unsealed, labeled by namespace ID", "namespace_id")
	EncryptionSystemSealed         = DefaultCounterVec("enc_system_payloads_sealed_total", "Total payloads of Temporal system workflow runs sealed whole because the proxy does not list them as readable or cannot decode them, labeled by namespace ID and reason", "namespace_id", "reason")
	EncryptionRunNotFound          = DefaultCounterVec("enc_run_not_found_total", "Total workflow runs the local cluster did not know when classifying them, labeled by namespace ID", "namespace_id")
	EncryptionRunClassifyFailures  = DefaultCounterVec("enc_run_classify_failures_total", "Total workflow runs that could not be classified as system or not, failing their message, labeled by namespace ID", "namespace_id")
	EncryptionNestedOpenSkipped    = DefaultCounterVec("enc_nested_open_skipped_total", "Total payloads of Temporal system workflow runs passed to the local cluster without opening what is nested inside, because the proxy could not decode them, labeled by reason", "reason")

	// Translation interceptor

	translationLabels  = []string{"kind", "message_type"}
	TranslationCount   = DefaultCounterVec("translation_success", "Count of message translations", translationLabels...)
	TranslationErrors  = DefaultCounterVec("translation_error", "Count of message translation errors", translationLabels...)
	TranslationLatency = DefaultHistogramVec("translation_latency", "Latency of message translations", translationLabels...)

	UTF8RepairTranslationKind = "utf8repair"
	NamespaceTranslationKind  = "namespace"
	SearchAttrTranslationKind = "search-attribute"
	HistoryBlobMessageType    = "HistoryEventBlob"
)

// GetGRPCClientMetrics helps the GRPC client metrics objects feel more like the server one
func GetGRPCClientMetrics(directionLabel string) *grpcprom.ClientMetrics {
	switch directionLabel {
	case "outbound":
		return GRPCOutboundClientMetrics
	case "inbound":
		return GRPCInboundClientMetrics
	case "intra_proxy":
		return GRPCIntraProxyClientMetrics
	case "extension":
		return GRPCExtensionClientMetrics
	}
	panic("unknown direction label: " + directionLabel)
}

func init() {
	// Deregister the existing NewGoCollector https://pkg.go.dev/github.com/prometheus/client_golang@v1.22.0/prometheus/collectors#NewGoCollector
	prometheus.Unregister(collectors.NewGoCollector())
	// Re-register the go collector with all non-debug metrics. See: https://pkg.go.dev/runtime/metrics
	prometheus.MustRegister(collectors.NewGoCollector(collectors.WithGoCollectorRuntimeMetrics(collectors.MetricsAll),
		collectors.WithoutGoCollectorRuntimeMetrics(collectors.MetricsDebug.Matcher)))
	prometheus.MustRegister(AdminServiceStreamsActive)
	prometheus.MustRegister(AdminServiceStreamDuration)
	prometheus.MustRegister(AdminServiceStreamsOpenedCount)
	prometheus.MustRegister(AdminServiceStreamsClosedCount)
	prometheus.MustRegister(AdminServiceStreamReqCount)
	prometheus.MustRegister(AdminServiceStreamRespCount)
	prometheus.MustRegister(AdminServiceStreamTerminatedCount)

	prometheus.MustRegister(LBHealthSuccessCount)
	prometheus.MustRegister(LBHealthCheckCount)

	prometheus.MustRegister(GRPCServerMetrics)
	prometheus.MustRegister(NewProxyCount)
	prometheus.MustRegister(GRPCServerStarted)
	prometheus.MustRegister(GRPCServerStopped)

	prometheus.MustRegister(GRPCOutboundClientMetrics)
	prometheus.MustRegister(GRPCInboundClientMetrics)
	prometheus.MustRegister(GRPCIntraProxyClientMetrics)
	prometheus.MustRegister(GRPCExtensionClientMetrics)
	prometheus.MustRegister(GRPCClientTimeToOutHeader)
	prometheus.MustRegister(GRPCClientTransportWaiting)

	// Mux Session
	prometheus.MustRegister(MuxSessionOpen)
	prometheus.MustRegister(MuxStreamsActive)
	prometheus.MustRegister(MuxObserverReportCount)
	prometheus.MustRegister(MuxSessionPingError)
	prometheus.MustRegister(MuxSessionPingLatency)
	prometheus.MustRegister(MuxSessionPingSuccess)

	// Mux Manager
	prometheus.MustRegister(MuxErrors)
	prometheus.MustRegister(ReceiverError)
	prometheus.MustRegister(MuxConnectionEstablish)
	prometheus.MustRegister(EstablisherError)
	prometheus.MustRegister(MuxServerDisconnected)
	prometheus.MustRegister(NumMuxesActive)
	prometheus.MustRegister(MuxPoolSessionsTarget)
	prometheus.MustRegister(MuxPoolSessionsAssigned)

	// Encryption
	prometheus.MustRegister(

		EncryptionKEKOps,
		EncryptionKEKOpDur,
		EncryptionDEKCacheHits,
		EncryptionDEKCacheMisses,
		EncryptionDEKCacheSize,
		EncryptionDEKOps,
		EncryptionDEKOpDur,
		EncryptionDEKRotations,
		EncryptionUnboundOpens,
		EncryptionNamespaceMismatches,
		EncryptionUnresolvedNamespaces,
		EncryptionOpaquePassed,
		EncryptionOpaqueRejected,
		EncryptionAdminVisitFailures,
		EncryptionSystemPassed,
		EncryptionSystemSealed,
		EncryptionRunNotFound,
		EncryptionRunClassifyFailures,
		EncryptionNestedOpenSkipped,
	)

	prometheus.MustRegister(TranslationCount)
	prometheus.MustRegister(TranslationErrors)
	prometheus.MustRegister(TranslationLatency)
}
