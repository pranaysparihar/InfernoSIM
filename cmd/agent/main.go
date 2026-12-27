package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"infernosim/pkg/agentotel"
	"infernosim/pkg/agentreliability"
	"infernosim/pkg/agentrunner"
	"infernosim/pkg/asyncapi"
	"infernosim/pkg/bundlev2"
	"infernosim/pkg/capture"
	"infernosim/pkg/contract"
	"infernosim/pkg/event"
	"infernosim/pkg/generator"
	"infernosim/pkg/grpcsim"
	"infernosim/pkg/heal"
	"infernosim/pkg/inject"
	"infernosim/pkg/kafkasim"
	"infernosim/pkg/matcher"
	"infernosim/pkg/mcpproxy"
	"infernosim/pkg/message"
	"infernosim/pkg/privacy"
	"infernosim/pkg/replay"
	"infernosim/pkg/replaydriver"
	"infernosim/pkg/reporting"
	"infernosim/pkg/scenario"
	"infernosim/pkg/simlint"
	"infernosim/pkg/simserver"
	"infernosim/pkg/simtemplate"
	"infernosim/pkg/stubproxy"
	"infernosim/pkg/testgen"
	"infernosim/pkg/workflow"
)

// Version variables set by goreleaser during build
var (
	version   = "dev"
	commit    = "none"
	date      = "unknown"
	versionBy = "goreleaser"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	// Top-level flags
	switch os.Args[1] {
	case "--version", "-v":
		fmt.Printf("infernosim version %s, commit %s, built at %s by %s\n", version, commit, date, versionBy)
		os.Exit(0)
	case "--help", "-h":
		printUsage()
		os.Exit(0)
	}

	switch os.Args[1] {
	case "capture", "record":
		os.Exit(runRecord(os.Args[2:]))
	case "replay":
		os.Exit(runReplay(os.Args[2:]))
	case "inspect":
		os.Exit(runInspect(os.Args[2:]))
	case "verify":
		os.Exit(runVerify(os.Args[2:]))
	case "diff":
		os.Exit(runDiff(os.Args[2:]))
	case "bundle":
		os.Exit(runBundle(os.Args[2:]))
	case "contract":
		os.Exit(runContract(os.Args[2:]))
	case "generate":
		os.Exit(runGenerate(os.Args[2:]))
	case "serve":
		os.Exit(runServe(os.Args[2:]))
	case "testgen":
		os.Exit(runTestgen(os.Args[2:]))
	case "heal":
		os.Exit(runHeal(os.Args[2:]))
	case "infra":
		os.Exit(runInfra(os.Args[2:]))
	case "kafka":
		os.Exit(runKafka(os.Args[2:]))
	case "workflow":
		os.Exit(runWorkflow(os.Args[2:]))
	case "lint":
		os.Exit(runLint(os.Args[2:]))
	case "match":
		os.Exit(runMatch(os.Args[2:]))
	case "agent":
		os.Exit(runAgentReliability(os.Args[2:]))
	case "version":
		fmt.Printf("infernosim version %s, commit %s, built at %s by %s\n", version, commit, date, versionBy)
		os.Exit(0)
	// legacy commands kept for backwards compatibility
	case "search":
		runSearch(os.Args[2:])
		os.Exit(0)
	case "strict-replay":
		runStrictReplay(os.Args[2:])
		os.Exit(0)
	default:
		if strings.HasPrefix(os.Args[1], "-") {
			runAgent()
			os.Exit(0)
		}
		fmt.Fprintf(os.Stderr, "infernosim: unknown command %q\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `Usage: infernosim <command> [flags]

Commands:
  capture  Capture incident traffic (starts an inbound proxy) [alias: record]
  inspect  Analyse an incident bundle (dependency graph, timeline)
  verify   Check replay safety of an incident bundle
  replay   Replay a captured incident against a target
  diff     Replay and show divergences from the captured baseline
  bundle   Seal or open an encrypted incident bundle v2
  contract Validate an incident against an OpenAPI 3.x contract
  generate Generate a simulation from OpenAPI or Protobuf schemas
  serve    Run an incident dependency simulator for local tests and containers
  testgen  Generate a readable local/CI test harness from an incident
  heal     Propose explainable, collision-checked semantic matcher rules
  infra    Exercise infrastructure recovery against isolated local services
  kafka    Capture, replay, and contract-test Kafka-compatible messages
  workflow Verify ordered HTTP, gRPC, and Kafka causal workflows
  lint     Validate a replay configuration and report design problems
  match    Explain semantic matcher decisions for a captured incident
  agent    Run deterministic agent reliability cases and stress exploration
  version  Print version information

General Flags:
  -v, --version  Print version and exit
  -h, --help     Show this help message

Examples:
  # Capture production traffic to an incident directory
  infernosim capture --forward localhost:8080 --out ./incident-001

  # Deep dive into captured dependencies
  infernosim inspect ./incident-001

  # Replay with state-aware substitution and diff analysis
  infernosim replay ./incident-001 --target http://staging-api:8080 --diff

  # Find the architectural breaking point (Auto-Envelope Search)
  infernosim search --log ./incident-001/inbound.log --target http://staging-api:8080`)
}

func runStrictReplay(args []string) {
	log.Println("Starting Strict Replay Context")
	replayCmd := flag.NewFlagSet("strict-replay", flag.ExitOnError)
	rLogFile := replayCmd.String("log", "events.log", "Event log to replay")
	rTarget := replayCmd.String("target", "", "Target base URL (e.g. http://localhost:8081)")
	allowWrites := replayCmd.Bool("allow-writes", false, "Permit POST/PUT/PATCH/DELETE against the selected target")
	replayCmd.Parse(args)

	if *rTarget == "" {
		log.Fatal("strict-replay requires --target")
	}

	replayer, err := replay.NewReplayer(*rLogFile, replay.ReplayConfig{Strict: true, AllowWrites: *allowWrites})
	if err != nil {
		log.Fatalf("Failed to initialize replay: %v", err)
	}

	if err := replayer.PreflightValidation(*rTarget); err != nil {
		log.Fatalf("PASS_FAIL: %v", err)
	}

	if err := replayer.Replay(); err != nil {
		log.Fatalf("Replay divergence: %v", err)
	}
}

func runSearch(args []string) {
	log.Println("Starting Search (Envelope) Subcommand Context")
	searchCmd := flag.NewFlagSet("search", flag.ExitOnError)
	sLogFile := searchCmd.String("log", "events.log", "Event log to replay")
	sTarget := searchCmd.String("target", "", "Target base URL")
	searchCmd.Parse(args)

	if *sTarget == "" {
		log.Fatal("Search requires --target")
	}

	fmt.Printf("Searching envelope for target %s using %s\n", *sTarget, *sLogFile)

	replayer, err := replay.NewReplayer(*sLogFile, replay.ReplayConfig{Strict: false})
	if err != nil {
		log.Fatalf("Failed to initialize replay search: %v", err)
	}

	if err := replayer.PreflightValidation(*sTarget); err != nil {
		log.Fatalf("PASS_FAIL: %v", err)
	}

	fanout := 1
	for {
		fmt.Printf("Testing fanout multiplier %d...\n", fanout)
		errs := make(chan error, fanout)
		var wg sync.WaitGroup
		for i := 0; i < fanout; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- replayer.Replay()
			}()
		}
		wg.Wait()
		close(errs)
		var replayErr error
		for err := range errs {
			if err != nil {
				replayErr = err
				break
			}
		}
		if replayErr != nil {
			fmt.Printf("=== FAIL_SLO_MISSED: Envelope breached at fanout %d ===\n", fanout)
			break
		}
		if fanout >= 5 {
			fmt.Printf("=== PASS_STRONG: Envelope stable up to fanout %d ===\n", fanout)
			break
		}
		fanout++
	}
}

func runAgent() {
	mode := flag.String("mode", "inbound", "Mode: 'inbound' or 'proxy'")
	listen := flag.String("listen", "127.0.0.1:8080", "Listen address (default: loopback; use 0.0.0.0 to expose externally)")
	forward := flag.String("forward", "", "Forward address (inbound mode)")
	logFile := flag.String("log", "events.log", "Event log file")
	httpsMode := flag.String("https-mode", "tunnel", "Outbound HTTPS behavior: 'tunnel' or 'mitm'")
	injectParam := flag.String("inject", "", "Fault injection config (e.g. jitter=50ms,drop=5%,reset=5%,status=503,rate=10%)")
	injectSeed := flag.Int64("inject-seed", 0, "Deterministic fault-injection seed (0 uses a random seed)")
	insecureUpstream := flag.Bool("insecure-upstream", false, "Skip TLS verification for upstream connections (UNSAFE — never use in production)")
	mitmAllowHosts := flag.String("mitm-allow-hosts", "", "Comma-separated hostnames permitted to receive MITM certs (default: localhost only)")
	allowPrivate := flag.Bool("allow-private-destinations", false, "Allow proxy access to loopback/private destinations (local development only)")
	captureSensitive := flag.Bool("capture-sensitive-data", false, "Store raw headers and bodies, including credentials and PII (UNSAFE)")
	privacyPolicyPath := flag.String("privacy-policy", "", "Privacy policy YAML for redaction and deterministic tokenization")
	flag.Parse()

	if *insecureUpstream {
		fmt.Fprintln(os.Stderr, "\u26a0️  WARNING: --insecure-upstream disables TLS certificate verification. Never use in production.")
	}

	logger, err := event.NewLogger(*logFile)
	if err != nil {
		log.Fatalf("Failed to open log file: %v", err)
	}
	defer logger.Close()

	injectCfg, err := inject.ParseConfig(*injectParam, *injectSeed)
	if err != nil {
		log.Fatalf("Failed to parse injection config: %v", err)
	}
	var privacyPolicy *privacy.Policy
	if *privacyPolicyPath != "" {
		privacyPolicy, err = privacy.Load(*privacyPolicyPath)
		if err != nil {
			log.Fatalf("Failed to load privacy policy: %v", err)
		}
	}

	useMITM := (*httpsMode == "mitm")
	var caStore *capture.CAStore
	if useMITM {
		caStore, err = capture.NewCAStore()
		if err != nil {
			log.Fatalf("Failed to initialize CA store: %v", err)
		}
		if *mitmAllowHosts != "" {
			caStore.AllowedHosts = strings.Split(*mitmAllowHosts, ",")
		}
		log.Println("HTTPS MITM Inspection ENABLED")
	} else {
		log.Println("HTTPS Tunneling only (No MITM inspection)")
	}

	ctx := &capture.ProxyContext{
		Logger:                   logger,
		CA:                       caStore,
		Inject:                   injectCfg,
		UseMITM:                  useMITM,
		AllowInsecureUpstream:    *insecureUpstream,
		AllowPrivateDestinations: *allowPrivate,
		CaptureSensitiveData:     *captureSensitive,
		Privacy:                  privacyPolicy,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)

	log.Printf("InfernoSIM agent starting | mode=%s listen=%s", *mode, *listen)

	switch *mode {
	case "inbound":
		if *forward == "" {
			log.Fatal("Inbound mode requires --forward host:port")
		}
		targetURL := &url.URL{Scheme: "http", Host: *forward}
		server, err := capture.StartInboundProxy(*listen, targetURL, ctx)
		if err != nil {
			log.Fatalf("Failed to start inbound proxy: %v", err)
		}
		log.Printf("Inbound proxy active → %s", *forward)
		<-stop
		log.Println("Shutting down inbound proxy")
		_ = server.Close()

	case "proxy":
		server, err := capture.StartForwardProxy(*listen, ctx)
		if err != nil {
			log.Fatalf("Failed to start forward proxy: %v", err)
		}
		log.Printf("Outbound proxy active")
		<-stop
		log.Println("Shutting down outbound proxy")
		_ = server.Close()

	default:
		log.Fatalf("Unknown mode: %s", *mode)
	}

	log.Println("InfernoSIM agent stopped")
}
func runReplay(args []string) (code int) {
	summary := NewReplaySummary()
	defer func() {
		if r := recover(); r != nil {
			summary.PrimaryFailureReason = fmt.Sprintf("panic: %v", r)
			summary.Outcome = "FAIL_INVALID_ENV"
		}
		summary.Finalize()
		summary.Print()
		code = summary.ExitStatus
	}()

	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	positionalIncident := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positionalIncident = args[0]
		args = args[1:]
	}

	incidentDir := fs.String(
		"incident",
		".",
		"Incident directory (contains inbound.log and outbound.log)",
	)

	timeScale := fs.Float64(
		"time-scale",
		1.0,
		"Time scale (forensic replay): 0.1=10x faster, 2.0=2x slower",
	)

	density := fs.Float64(
		"density",
		1.0,
		"Replay density multiplier (CI/stress): 1=faithful, 10=10x denser",
	)

	minGap := fs.Duration(
		"min-gap",
		2*time.Millisecond,
		"Minimum gap between replayed requests (prevents busy loops)",
	)

	runs := fs.Int(
		"runs",
		10,
		"Number of replay runs",
	)

	maxWallTime := fs.Duration(
		"max-wall-time",
		30*time.Second,
		"Maximum wall-clock time for replay",
	)

	maxIdleTime := fs.Duration(
		"max-idle-time",
		5*time.Second,
		"Maximum idle time without replay progress",
	)

	maxEvents := fs.Int(
		"max-events",
		0,
		"Maximum number of inbound events to replay (0 = no cap)",
	)
	fanout := fs.Int(
		"fanout",
		1,
		"Concurrent causal replay workers per run",
	)
	window := fs.Duration(
		"window",
		0,
		"SLO evaluation window; when set, replay fails if target throughput is not achieved within this duration",
	)
	targetBase := fs.String(
		"target-base",
		"http://localhost:18080",
		"Replay target base URL for inbound request playback",
	)
	stubListen := fs.String(
		"stub-listen",
		":19000",
		"Replay stub proxy listen address",
	)
	stubCompatListen := fs.String(
		"stub-compat-listen",
		":9000",
		"Optional compatibility listen address for apps using a fixed outbound proxy port",
	)
	httpsStub := fs.Bool("https-stub", false, "Enable native HTTPS CONNECT response stubbing with the InfernoSIM CA")
	stubCADir := fs.String("stub-ca-dir", "", "Directory containing the HTTPS stub CA (default: ~/.infernosim/ca)")
	stubAllowHosts := fs.String("stub-mitm-allow-hosts", "", "Comma-separated HTTPS dependency hosts allowed for TLS stubbing")
	diff := fs.Bool("diff", false, "Show detailed differences between captured and replayed events")
	safeMode := fs.Bool("safe-mode", true, "Skip non-idempotent requests (POST/PUT/PATCH/DELETE) during replay")
	allowWrites := fs.Bool("allow-writes", false, "Permit replay of POST/PUT/PATCH/DELETE requests (requires an explicit safe target)")
	configFile := fs.String("config", "", "Path to replay.yaml config file (overrides defaults)")
	openAPIFile := fs.String("openapi", "", "OpenAPI 3.x document used to validate baseline and replay responses")
	reportFormats := fs.String("report-formats", "", "Comma-separated report formats: junit,sarif,html")
	reportDir := fs.String("report-dir", "", "Report output directory (default: <incident>/reports)")

	injectFlags := multiFlag{}
	fs.Var(
		&injectFlags,
		"inject",
		`Injection rule, e.g. --inject "dep=worldtimeapi.org latency=+200ms"`,
	)

	if err := fs.Parse(args); err != nil {
		summary.PrimaryFailureReason = fmt.Sprintf("Flag parse error: %v", err)
		summary.Outcome = "FAIL_INVALID_ENV"
		return
	}

	if positionalIncident != "" {
		*incidentDir = positionalIncident
	} else if fs.NArg() > 0 {
		*incidentDir = fs.Arg(0)
	}
	if *allowWrites {
		*safeMode = false
	}
	summary.ArtifactDir = *incidentDir
	summary.ReportFormats = splitNonEmpty(*reportFormats)
	for _, format := range summary.ReportFormats {
		switch strings.ToLower(format) {
		case "junit", "sarif", "html":
		default:
			summary.PrimaryFailureReason = fmt.Sprintf("unsupported report format %q", format)
			summary.Outcome = "FAIL_INVALID_ENV"
			return
		}
	}
	summary.ReportDir = *reportDir
	if summary.ReportDir == "" && len(summary.ReportFormats) > 0 {
		summary.ReportDir = filepath.Join(*incidentDir, "reports")
	}
	summary.PreviousRun = loadReplaySnapshot(*incidentDir)

	// ---- resolve logs ----
	inboundLog := filepath.Join(*incidentDir, "inbound.log")
	outboundLog := filepath.Join(*incidentDir, "outbound.log")

	// ---- apply replay.yaml config (flags override yaml) ----
	resolvedConfigFile := *configFile
	if resolvedConfigFile == "" {
		bundleConfig := filepath.Join(*incidentDir, "replay.yaml")
		if _, err := os.Stat(bundleConfig); err == nil {
			resolvedConfigFile = bundleConfig
		}
	}
	var stateAdapters []replaydriver.StateAdapter
	var chaosDelay time.Duration
	var chaosRequest int
	var matchingCfg matcher.Config
	var scenariosCfg []scenario.Config
	var templatesCfg simtemplate.Config
	var httpsCfg replaydriver.HTTPSStubConfig
	if resolvedConfigFile != "" {
		yamlCfg, err := replaydriver.LoadReplayConfig(resolvedConfigFile)
		if err != nil {
			summary.PrimaryFailureReason = err.Error()
			summary.Outcome = "FAIL_INVALID_ENV"
			return
		}
		if yamlCfg.Target != "" && *targetBase == "http://localhost:18080" {
			*targetBase = yamlCfg.Target
		}
		if yamlCfg.Runs > 0 && *runs == 10 {
			*runs = yamlCfg.Runs
		}
		if yamlCfg.TimeScale > 0 && *timeScale == 1.0 {
			*timeScale = yamlCfg.TimeScale
		}
		if yamlCfg.SafeMode {
			*safeMode = true
		}
		chaosDelay, _ = yamlCfg.Chaos.ChaosDelay()
		chaosRequest = yamlCfg.Chaos.Latency.Request
		matchingCfg = yamlCfg.Matching
		scenariosCfg = yamlCfg.Scenarios
		templatesCfg = yamlCfg.Templates
		httpsCfg = yamlCfg.Stub.HTTPS
		if yamlCfg.State.File != "" {
			statePath := yamlCfg.State.File
			if !filepath.IsAbs(statePath) {
				statePath = filepath.Join(filepath.Dir(resolvedConfigFile), statePath)
			}
			stateAdapters = append(stateAdapters, &replaydriver.FileStateAdapter{Path: statePath})
		}
	}
	if *httpsStub {
		httpsCfg.Enabled = true
	}
	if *stubCADir != "" {
		httpsCfg.CADir = *stubCADir
	}
	if *stubAllowHosts != "" {
		httpsCfg.AllowHosts = splitNonEmpty(*stubAllowHosts)
	}

	executeReplay(replayExecutionInput{
		Runs:          *runs,
		TimeScale:     *timeScale,
		Density:       *density,
		MinGap:        *minGap,
		MaxWallTime:   *maxWallTime,
		MaxIdleTime:   *maxIdleTime,
		MaxEvents:     *maxEvents,
		InboundLog:    inboundLog,
		OutboundLog:   outboundLog,
		InjectFlags:   injectFlags,
		TargetBase:    *targetBase,
		StubListen:    *stubListen,
		StubCompat:    *stubCompatListen,
		Fanout:        *fanout,
		Window:        *window,
		Diff:          *diff,
		SafeMode:      *safeMode,
		ConfigFile:    resolvedConfigFile,
		StateAdapters: stateAdapters,
		ChaosDelay:    chaosDelay,
		ChaosRequest:  chaosRequest,
		Matching:      matchingCfg,
		Scenarios:     scenariosCfg,
		Templates:     templatesCfg,
		HTTPSStub:     httpsCfg,
		OpenAPIFile:   *openAPIFile,
	}, &summary)
	return
}

/*
HELPER: multi-value --inject flag
*/
type multiFlag []string

func (m *multiFlag) String() string { return "" }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func splitNonEmpty(value string) []string {
	var out []string
	for _, item := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func validatedReportFormats(value string) ([]string, error) {
	formats := splitNonEmpty(value)
	for _, format := range formats {
		switch strings.ToLower(format) {
		case "junit", "sarif", "html":
		default:
			return nil, fmt.Errorf("unsupported report format %q (expected junit, sarif, or html)", format)
		}
	}
	return formats, nil
}

type ReplayOutcome struct {
	RunIndex        int
	TotalEvents     int
	CompletedEvents int
	WallTime        time.Duration
	Completed       bool
	Fingerprint     string
	Detail          string
}

type ReplaySummary struct {
	Outcome                string
	RunsRequested          int
	RunsExecuted           int
	RunsCompleted          int
	InboundEventsReplayed  int
	OutboundEventsObserved int
	OutboundEventsExpected int
	OutboundVerification   string
	ProxyStatus            string
	InjectionsApplied      string
	DependenciesExercised  bool
	DeterministicRuns      int
	NonDeterministicRuns   int
	PrimaryFailureReason   string
	Recommendation         string
	WhatNotTested          []string
	Outcomes               []ReplayOutcome
	Lines                  []string
	ExitStatus             int
	TransparentMode        bool
	Fanout                 int
	Window                 time.Duration
	TargetInbound          int
	TargetOutbound         int
	Elapsed                time.Duration
	AchievedRPS            float64
	TargetRPS              float64
	LimitingFactor         string
	EnvelopeInboundRPS     string
	EnvelopeFanout         string
	EnvelopeLatency        string
	DeltaFanout            string
	DeltaRate              string
	DeltaOutbound          string
	MaxInjectedLatency     time.Duration
	MaxInjectedTimeout     time.Duration
	PreviousRun            *ReplaySnapshot
	Diff                   bool
	DiffResults            []*replaydriver.EventDiff
	ArtifactDir            string
	Findings               []reporting.Finding
	ReportFormats          []string
	ReportDir              string
}

type ReplaySnapshot struct {
	Timestamp        time.Time `json:"timestamp"`
	Outcome          string    `json:"outcome"`
	Fanout           int       `json:"fanout"`
	AchievedRPS      float64   `json:"achieved_rps"`
	OutboundObserved int       `json:"outbound_observed"`
	OutboundTarget   int       `json:"outbound_target"`
	MaxLatencyMS     int64     `json:"max_latency_ms"`
}

type replayExecutionInput struct {
	Runs          int
	TimeScale     float64
	Density       float64
	MinGap        time.Duration
	MaxWallTime   time.Duration
	MaxIdleTime   time.Duration
	MaxEvents     int
	InboundLog    string
	OutboundLog   string
	InjectFlags   []string
	TargetBase    string
	StubListen    string
	StubCompat    string
	Fanout        int
	Window        time.Duration
	Diff          bool
	SafeMode      bool
	ConfigFile    string
	StateAdapters []replaydriver.StateAdapter
	ChaosDelay    time.Duration
	ChaosRequest  int
	Matching      matcher.Config
	Scenarios     []scenario.Config
	Templates     simtemplate.Config
	HTTPSStub     replaydriver.HTTPSStubConfig
	OpenAPIFile   string
}

func NewReplaySummary() ReplaySummary {
	return ReplaySummary{
		ProxyStatus:           "UNKNOWN",
		InjectionsApplied:     "none",
		DependenciesExercised: false,
	}
}

func (s *ReplaySummary) Finalize() {
	s.Outcome = computeOutcome(s)
	s.LimitingFactor = deriveLimitingFactor(s)
	deriveEnvelope(s)
	deriveDelta(s)
	s.Recommendation = recommendationForOutcome(s.Outcome)
	if len(s.DiffResults) > 0 {
		s.Recommendation = "Inspect the reported status, header, body, and latency changes before accepting the release."
	}
	s.WhatNotTested = computeWhatNotTested(s)
	s.ExitStatus = exitCodeFromOutcome(s.Outcome)
	s.Lines = buildSummaryLines(s)
}

func (s *ReplaySummary) Print() {
	out := strings.Join(s.Lines, "\n") + "\n"
	fmt.Print(out)
	outputDir := s.ArtifactDir
	if outputDir == "" {
		outputDir = "."
	}
	_ = os.WriteFile(filepath.Join(outputDir, "replay_result.txt"), []byte(out), 0o600)
	if len(s.ReportFormats) > 0 {
		written, err := reporting.WriteFormats(s.ReportDir, s.ReportFormats, reporting.Result{
			Tool:      "InfernoSIM",
			Outcome:   s.Outcome,
			Summary:   primaryFailureOrNone(s.PrimaryFailureReason),
			Generated: time.Now().UTC(),
			Findings:  s.Findings,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "report generation failed: %v\n", err)
		} else {
			for _, path := range written {
				fmt.Printf("Report: %s\n", path)
			}
		}
	}
	saveReplaySnapshot(s)
}

func executeReplay(input replayExecutionInput, summary *ReplaySummary) {
	start := time.Now()
	summary.RunsRequested = input.Runs
	summary.TransparentMode = os.Getenv("INFERNOSIM_TRANSPARENT") == "1"
	if input.Fanout < 1 {
		summary.PrimaryFailureReason = "fanout must be >= 1"
		summary.Outcome = "FAIL_INVALID_ENV"
		return
	}
	summary.Fanout = input.Fanout
	summary.Window = input.Window

	if _, err := os.Stat(input.InboundLog); err != nil {
		summary.PrimaryFailureReason = fmt.Sprintf("Inbound log not found: %s (%v)", input.InboundLog, err)
		summary.Outcome = "FAIL_INVALID_ENV"
		return
	}
	if _, err := os.Stat(input.OutboundLog); err == nil {
		summary.OutboundVerification = "enabled"
	} else {
		summary.OutboundVerification = "skipped (no outbound.log)"
		fmt.Println("note: outbound.log not found — running inbound-only replay")
	}

	events, err := replaydriver.LoadInboundEvents(input.InboundLog)
	if err != nil {
		summary.PrimaryFailureReason = fmt.Sprintf("Failed to load inbound log: %v", err)
		summary.Outcome = "FAIL_INVALID_ENV"
		return
	}
	if len(events) == 0 {
		summary.PrimaryFailureReason = "No inbound requests found in incident"
		summary.Outcome = "FAIL_NO_COVERAGE"
		return
	}
	if input.MaxEvents > 0 && len(events) > input.MaxEvents {
		events = events[:input.MaxEvents]
	}
	var openAPIValidator *contract.Validator
	if input.OpenAPIFile != "" {
		openAPIValidator, err = contract.Load(input.OpenAPIFile)
		if err != nil {
			summary.PrimaryFailureReason = err.Error()
			summary.Outcome = "FAIL_INVALID_ENV"
			return
		}
		summary.Findings = append(summary.Findings, openAPIValidator.ValidateEvents(events, "baseline")...)
	}

	expectedOutbound, err := stubproxy.LoadOutboundEvents(input.OutboundLog)
	expectedOutboundPerReplay := 0
	if err == nil {
		expectedOutboundPerReplay = len(expectedOutbound)
	}
	summary.TargetInbound = len(events) * input.Runs * input.Fanout
	summary.TargetOutbound = expectedOutboundPerReplay * input.Runs * input.Fanout
	summary.OutboundEventsExpected = summary.TargetOutbound

	rules, err := inject.ParseRules(input.InjectFlags)
	if err != nil {
		summary.PrimaryFailureReason = fmt.Sprintf("Invalid injection: %v", err)
		summary.Outcome = "FAIL_INVALID_ENV"
		return
	}
	summary.InjectionsApplied = injectionsAppliedLabel(rules)
	for _, r := range rules {
		if r.AddLatency > summary.MaxInjectedLatency {
			summary.MaxInjectedLatency = r.AddLatency
		}
		if r.Timeout > summary.MaxInjectedTimeout {
			summary.MaxInjectedTimeout = r.Timeout
		}
	}

	// Do not append observed replay traffic into the captured outbound incident log.
	var stubCA *capture.CAStore
	if input.HTTPSStub.Enabled {
		if input.HTTPSStub.CADir != "" {
			stubCA, err = capture.NewCAStoreAt(input.HTTPSStub.CADir)
		} else {
			stubCA, err = capture.NewCAStore()
		}
		if err != nil {
			summary.PrimaryFailureReason = fmt.Sprintf("HTTPS stub CA init failed: %v", err)
			summary.Outcome = "FAIL_INVALID_ENV"
			return
		}
		stubCA.AllowedHosts = input.HTTPSStub.AllowHosts
		fmt.Printf("HTTPS dependency stubbing enabled; trust CA %s\n", stubCA.CertificatePath())
	}
	stub, err := stubproxy.NewWithOptions(input.OutboundLog, "", rules, stubproxy.Options{
		Matching:  input.Matching,
		Scenarios: input.Scenarios,
		Templates: input.Templates,
		TLSCA:     stubCA,
	})
	if err != nil {
		summary.PrimaryFailureReason = fmt.Sprintf("Stub proxy init failed: %v", err)
		summary.Outcome = "FAIL_INVALID_ENV"
		return
	}

	cleanupRules := func() {}
	if summary.TransparentMode {
		cleanup, err := installTransparentRedirect()
		if err != nil {
			summary.PrimaryFailureReason = fmt.Sprintf("iptables setup failed: %v", err)
			summary.Outcome = "FAIL_INVALID_ENV"
			return
		}
		cleanupRules = cleanup
	}
	defer cleanupRules()

	stubListen := input.StubListen
	if strings.TrimSpace(stubListen) == "" {
		stubListen = ":19000"
	}
	listener, err := net.Listen("tcp", stubListen)
	if err != nil {
		summary.ProxyStatus = "FAILED"
		summary.PrimaryFailureReason = fmt.Sprintf("Stub proxy bind failed: %v", err)
		summary.Outcome = "FAIL_INVALID_ENV"
		return
	}
	summary.ProxyStatus = "BOUND"

	go func() {
		log.Printf("Stub proxy active on %s", stubListen)
		if summary.TransparentMode {
			if err := stub.ServeTransparent(listener); err != nil && !isExpectedShutdownErr(err) {
				log.Printf("Stub proxy error: %v", err)
			}
			return
		}
		stubServer := &http.Server{Handler: stub.Handler()}
		if err := stubServer.Serve(listener); err != nil && !isExpectedShutdownErr(err) {
			log.Printf("Stub proxy error: %v", err)
		}
	}()
	defer func() {
		_ = listener.Close()
	}()
	if !summary.TransparentMode {
		compatListen := strings.TrimSpace(input.StubCompat)
		if compatListen != "" && compatListen != stubListen {
			compatListener, compatErr := net.Listen("tcp", compatListen)
			if compatErr != nil {
				log.Printf("Stub proxy compat listen skipped on %s: %v", compatListen, compatErr)
			} else {
				go func() {
					log.Printf("Stub proxy compat active on %s", compatListen)
					stubServer := &http.Server{Handler: stub.Handler()}
					if err := stubServer.Serve(compatListener); err != nil && !isExpectedShutdownErr(err) {
						log.Printf("Stub proxy compat error: %v", err)
					}
				}()
				defer func() {
					_ = compatListener.Close()
				}()
			}
		}
	}

	var referenceFingerprint [32]byte
	var referenceSet bool
	var nonDeterministic bool
	contractEvaluated := false

	for i := 0; i < input.Runs; i++ {
		stub.Reset()
		stub.ConfigureReplayCardinality(input.Fanout > 1, expectedOutboundPerReplay*input.Fanout)
		runStart := time.Now()
		remaining := input.MaxWallTime - time.Since(start)
		if remaining <= 0 {
			summary.PrimaryFailureReason = "Replay exceeded max wall time before run start"
			break
		}

		type replayWaveResult struct {
			result replaydriver.ReplayResult
			err    error
		}
		results := make(chan replayWaveResult, input.Fanout)
		var wg sync.WaitGroup
		for worker := 0; worker < input.Fanout; worker++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := replaydriver.ReplayEvents(
					events,
					input.TargetBase,
					replaydriver.ReplayConfig{
						TimeScale:     input.TimeScale,
						Density:       input.Density,
						MinGap:        input.MinGap,
						MaxWallClock:  remaining,
						MaxIdleTime:   input.MaxIdleTime,
						MaxEvents:     input.MaxEvents,
						SafeMode:      input.SafeMode,
						StateAdapters: input.StateAdapters,
						ChaosDelay:    input.ChaosDelay,
						ChaosRequest:  input.ChaosRequest,
					},
				)
				results <- replayWaveResult{result: r, err: err}
			}()
		}
		wg.Wait()
		close(results)
		summary.RunsExecuted++
		waveComplete := true
		waveInbound := 0
		for wr := range results {
			if wr.err != nil {
				summary.PrimaryFailureReason = fmt.Sprintf("Replay failed: %v", wr.err)
				summary.Outcome = "FAIL_STALLED"
				waveComplete = false
				continue
			}
			if wr.result.TimeExpanded || wr.result.Stalled {
				summary.PrimaryFailureReason = wr.result.TimeExpandedReason
				if wr.result.Stalled {
					summary.PrimaryFailureReason = wr.result.StalledReason
				}
				summary.Outcome = "FAIL_STALLED"
				waveComplete = false
			}
			waveInbound += wr.result.CompletedEvents
			if !referenceSet {
				referenceFingerprint = wr.result.Fingerprint
				referenceSet = true
			} else if wr.result.Fingerprint != referenceFingerprint {
				nonDeterministic = true
			}

			if input.Diff && len(wr.result.ReplayedEvents) > 0 {
				for idx, replayed := range wr.result.ReplayedEvents {
					if idx < len(events) {
						d := replaydriver.CompareEvents(events[idx], replayed, idx+1)
						if d != nil {
							summary.DiffResults = append(summary.DiffResults, d)
						}
					}
				}
			}
			if openAPIValidator != nil && !contractEvaluated {
				summary.Findings = append(summary.Findings, openAPIValidator.ValidateEvents(wr.result.ReplayedEvents, "candidate")...)
				summary.Findings = append(summary.Findings, contract.DriftFindings(events, wr.result.ReplayedEvents)...)
				contractEvaluated = true
			}
		}
		summary.InboundEventsReplayed += waveInbound
		outboundObserved := stub.ObservedCount()
		summary.OutboundEventsObserved += outboundObserved
		summary.DependenciesExercised = summary.OutboundEventsObserved > 0
		if stub.ForwardErrors() > 0 {
			summary.PrimaryFailureReason = "Proxy forwarding failed"
			summary.Outcome = "FAIL_PROXY_FORWARDING"
			break
		}
		if reasons := stub.DivergenceReasons(); len(reasons) > 0 {
			summary.PrimaryFailureReason = reasons[0]
			summary.Outcome = "FAIL_NON_DETERMINISTIC"
			waveComplete = false
		}
		if waveComplete {
			summary.RunsCompleted++
		} else {
			break
		}

		outcome := ReplayOutcome{
			RunIndex:        i + 1,
			TotalEvents:     len(events) * input.Fanout,
			CompletedEvents: waveInbound,
			WallTime:        time.Since(runStart),
			Completed:       waveComplete,
			Detail:          fmt.Sprintf("fanout=%d", input.Fanout),
		}
		summary.Outcomes = append(summary.Outcomes, outcome)

	}
	if input.Diff {
		replaydriver.PrintDiffs(summary.DiffResults)
		if len(summary.DiffResults) > 0 && !strings.HasPrefix(summary.Outcome, "FAIL_") {
			summary.Outcome = "FAIL_NON_DETERMINISTIC"
			summary.PrimaryFailureReason = fmt.Sprintf("%d replay response divergence(s) detected", len(summary.DiffResults))
		}
	}
	if len(summary.Findings) > 0 && !strings.HasPrefix(summary.Outcome, "FAIL_") {
		summary.Outcome = "FAIL_CONTRACT_DRIFT"
		summary.PrimaryFailureReason = fmt.Sprintf("%d OpenAPI or contract drift finding(s) detected", len(summary.Findings))
	}
	summary.Elapsed = time.Since(start)
	if summary.Elapsed > 0 {
		summary.AchievedRPS = float64(summary.InboundEventsReplayed) / summary.Elapsed.Seconds()
	}
	if summary.Window > 0 {
		summary.TargetRPS = float64(summary.TargetInbound) / summary.Window.Seconds()
		if summary.InboundEventsReplayed < summary.TargetInbound || summary.Elapsed > summary.Window {
			summary.Outcome = "FAIL_SLO_MISSED"
			if summary.PrimaryFailureReason == "" {
				summary.PrimaryFailureReason = fmt.Sprintf(
					"SLO miss: inbound replayed %d/%d in %s (window %s, achieved %.2f req/s, target %.2f req/s)",
					summary.InboundEventsReplayed,
					summary.TargetInbound,
					summary.Elapsed.Round(time.Millisecond),
					summary.Window,
					summary.AchievedRPS,
					summary.TargetRPS,
				)
			}
		}
	}

	if summary.RunsExecuted > 1 && nonDeterministic {
		summary.NonDeterministicRuns = 1
		if summary.PrimaryFailureReason == "" {
			summary.PrimaryFailureReason = "Non-deterministic fingerprints observed"
		}
	} else {
		summary.DeterministicRuns = summary.RunsCompleted
	}
}

func computeOutcome(summary *ReplaySummary) string {
	if strings.HasPrefix(summary.Outcome, "FAIL_") {
		return summary.Outcome
	}
	if summary.ProxyStatus == "FAILED" {
		return "FAIL_INVALID_ENV"
	}
	if summary.TransparentMode && summary.OutboundEventsExpected > 0 && summary.OutboundEventsObserved == 0 {
		return "FAIL_TRANSPARENT_PROXY"
	}
	if summary.OutboundEventsExpected > 0 && summary.OutboundEventsObserved == 0 {
		return "FAIL_NO_COVERAGE"
	}
	if summary.Window > 0 && summary.InboundEventsReplayed < summary.TargetInbound {
		return "FAIL_SLO_MISSED"
	}
	if summary.RunsExecuted > 1 && summary.NonDeterministicRuns > 0 {
		return "FAIL_NON_DETERMINISTIC"
	}
	if summary.PrimaryFailureReason != "" && summary.RunsCompleted == 0 {
		return "FAIL_STALLED"
	}
	if summary.RunsCompleted == summary.RunsRequested && summary.DependenciesExercised {
		return "PASS_STRONG"
	}
	return "PASS_WEAK"
}

func computeWhatNotTested(summary *ReplaySummary) []string {
	var gaps []string
	if summary.InboundEventsReplayed == 0 {
		gaps = append(gaps, "No inbound events replayed")
	}
	if summary.OutboundEventsObserved == 0 {
		gaps = append(gaps, "No outbound calls observed")
	}
	if summary.TransparentMode && summary.OutboundEventsExpected > 0 && summary.OutboundEventsObserved == 0 {
		gaps = append(gaps, "Transparent redirect did not capture outbound traffic")
	}
	if summary.ProxyStatus != "BOUND" {
		gaps = append(gaps, "Outbound stub proxy not bound")
	}
	if !summary.DependenciesExercised {
		gaps = append(gaps, "Dependencies not exercised")
	}
	if summary.InjectionsApplied == "none" {
		gaps = append(gaps, "Fault injections not exercised")
	}
	if summary.RunsExecuted < summary.RunsRequested {
		gaps = append(gaps, "Not all requested runs executed")
	}
	if summary.Window > 0 && summary.InboundEventsReplayed < summary.TargetInbound {
		gaps = append(gaps, "Replay SLO not met for requested window")
	}
	return gaps
}

func buildSummaryLines(summary *ReplaySummary) []string {
	lines := []string{
		"--------------------------------",
		"InfernoSIM Replay Summary",
		"--------------------------------",
		fmt.Sprintf("Outcome: %s", summary.Outcome),
		fmt.Sprintf("Runs requested: %d", summary.RunsRequested),
		fmt.Sprintf("Runs executed: %d", summary.RunsExecuted),
		fmt.Sprintf("Runs completed: %d", summary.RunsCompleted),
		fmt.Sprintf("Fanout: %d", summary.Fanout),
		fmt.Sprintf("Window: %s", summary.Window),
		fmt.Sprintf("Deterministic runs: %d / %d", summary.DeterministicRuns, summary.RunsExecuted),
		fmt.Sprintf("Inbound events replayed: %d", summary.InboundEventsReplayed),
		fmt.Sprintf("Inbound target: %d", summary.TargetInbound),
		fmt.Sprintf("Outbound events observed: %d", summary.OutboundEventsObserved),
		fmt.Sprintf("Outbound events expected: %d", summary.OutboundEventsExpected),
		fmt.Sprintf("Outbound target: %d", summary.TargetOutbound),
		fmt.Sprintf("Outbound verification: %s", summary.OutboundVerification),
		fmt.Sprintf("Elapsed: %s", summary.Elapsed.Round(time.Millisecond)),
		fmt.Sprintf("Achieved rate (req/s): %.2f", summary.AchievedRPS),
		fmt.Sprintf("Target rate (req/s): %.2f", summary.TargetRPS),
		fmt.Sprintf("Stub proxy status: %s", summary.ProxyStatus),
		fmt.Sprintf("Injections applied: %s", summary.InjectionsApplied),
		fmt.Sprintf("Dependencies exercised: %t", summary.DependenciesExercised),
		fmt.Sprintf("Primary failure reason: %s", primaryFailureOrNone(summary.PrimaryFailureReason)),
		fmt.Sprintf("Actionable recommendation: %s", summary.Recommendation),
		fmt.Sprintf("Limiting factor: %s", summary.LimitingFactor),
		"",
		"SUSTAINABLE ENVELOPE (observed)",
		fmt.Sprintf("- Max stable inbound rate: %s", summary.EnvelopeInboundRPS),
		fmt.Sprintf("- Max stable fanout: %s", summary.EnvelopeFanout),
		fmt.Sprintf("- Dependency p95 latency tolerance: %s", summary.EnvelopeLatency),
		"",
		"Change from last run:",
		fmt.Sprintf("- Fanout: %s", summary.DeltaFanout),
		fmt.Sprintf("- Achieved rate: %s", summary.DeltaRate),
		fmt.Sprintf("- Outbound completion: %s", summary.DeltaOutbound),
		"",
		"WHAT THIS RUN DID NOT TEST",
	}

	if len(summary.WhatNotTested) == 0 {
		lines = append(lines, "- None")
	} else {
		for _, item := range summary.WhatNotTested {
			lines = append(lines, fmt.Sprintf("- %s", item))
		}
	}

	lines = append(lines, "--------------------------------")
	return lines
}

func injectionsAppliedLabel(rules []inject.Rule) string {
	if len(rules) == 0 {
		return "none"
	}
	hasLatency := false
	hasTimeout := false
	for _, r := range rules {
		if r.AddLatency > 0 {
			hasLatency = true
		}
		if r.Timeout > 0 {
			hasTimeout = true
		}
	}
	if hasLatency && hasTimeout {
		return "latency+timeout"
	}
	if hasLatency {
		return "latency"
	}
	if hasTimeout {
		return "timeout"
	}
	return "none"
}

func recommendationForOutcome(outcome string) string {
	switch outcome {
	case "PASS_STRONG":
		return "Keep using replay for regression detection."
	case "PASS_WEAK":
		return "Increase coverage by exercising dependencies and completing all runs."
	case "FAIL_NON_DETERMINISTIC":
		return "Disable retries and reduce concurrency for deterministic replay."
	case "FAIL_INVALID_ENV":
		return "Fix environment permissions, ports, or configuration and retry."
	case "FAIL_PROXY_FORWARDING":
		return "Ensure HTTP_PROXY points to InfernoSIM and outbound forwarding is reachable."
	case "FAIL_TRANSPARENT_PROXY":
		return "Verify iptables redirect to port 19000 and ensure NET_ADMIN is enabled."
	case "FAIL_NO_COVERAGE":
		return "Ensure outbound dependencies are reachable and instrumented."
	case "FAIL_STALLED":
		return "Reduce load or increase timeouts to avoid stalls."
	case "FAIL_SLO_MISSED":
		return "Lower fanout or increase window; then inspect app saturation limits and outbound dependency latency."
	case "FAIL_CONTRACT_DRIFT":
		return "Review the OpenAPI and response-drift findings before accepting the release."
	default:
		return "Inspect logs for additional details."
	}
}

func deriveLimitingFactor(summary *ReplaySummary) string {
	if summary.Outcome == "PASS_STRONG" || summary.Outcome == "PASS_WEAK" {
		return "NONE"
	}
	if len(summary.DiffResults) > 0 {
		return "RESPONSE_DIVERGENCE"
	}
	if len(summary.Findings) > 0 {
		return "CONTRACT_DRIFT"
	}
	if summary.MaxInjectedTimeout > 0 {
		return "DEPENDENCY_TIMEOUT"
	}
	if summary.MaxInjectedLatency > 0 &&
		(summary.OutboundEventsObserved < summary.InboundEventsReplayed ||
			strings.Contains(summary.PrimaryFailureReason, "wall-clock")) {
		return "OUTBOUND_DEPENDENCY_LATENCY"
	}
	if summary.OutboundEventsObserved == 0 && summary.ProxyStatus == "BOUND" {
		return "PROXY_BACKPRESSURE"
	}
	if summary.OutboundEventsObserved > 0 && summary.OutboundEventsObserved < summary.InboundEventsReplayed {
		return "CONNECTION_POOL_EXHAUSTION"
	}
	return "APPLICATION_CPU"
}

func deriveEnvelope(summary *ReplaySummary) {
	summary.EnvelopeInboundRPS = "unknown"
	summary.EnvelopeFanout = "unknown"
	summary.EnvelopeLatency = "unknown"

	if summary.Outcome == "PASS_STRONG" {
		summary.EnvelopeInboundRPS = fmt.Sprintf("~%.2f req/s", summary.AchievedRPS)
		summary.EnvelopeFanout = fmt.Sprintf("~%d", summary.Fanout)
		if summary.MaxInjectedLatency > 0 {
			summary.EnvelopeLatency = fmt.Sprintf("~%s", summary.MaxInjectedLatency)
		} else {
			summary.EnvelopeLatency = "baseline only (no latency injection in this run)"
		}
		return
	}

	if summary.PreviousRun != nil && strings.HasPrefix(summary.PreviousRun.Outcome, "PASS") {
		summary.EnvelopeInboundRPS = fmt.Sprintf("~%.2f req/s (from previous pass)", summary.PreviousRun.AchievedRPS)
		summary.EnvelopeFanout = fmt.Sprintf("~%d (from previous pass)", summary.PreviousRun.Fanout)
		if summary.PreviousRun.MaxLatencyMS > 0 {
			summary.EnvelopeLatency = fmt.Sprintf("~%dms (from previous pass)", summary.PreviousRun.MaxLatencyMS)
		}
	}
}

func deriveDelta(summary *ReplaySummary) {
	summary.DeltaFanout = "n/a (no previous run)"
	summary.DeltaRate = "n/a (no previous run)"
	summary.DeltaOutbound = "n/a (no previous run)"

	prev := summary.PreviousRun
	if prev == nil {
		return
	}

	fDelta := summary.Fanout - prev.Fanout
	summary.DeltaFanout = fmt.Sprintf("%+d", fDelta)

	if prev.AchievedRPS > 0 {
		ratePct := ((summary.AchievedRPS - prev.AchievedRPS) / prev.AchievedRPS) * 100.0
		summary.DeltaRate = fmt.Sprintf("%+.1f%%", ratePct)
	}

	currComp := completionRatio(summary.OutboundEventsObserved, summary.TargetOutbound)
	prevComp := completionRatio(prev.OutboundObserved, prev.OutboundTarget)
	if prevComp > 0 {
		compPct := ((currComp - prevComp) / prevComp) * 100.0
		summary.DeltaOutbound = fmt.Sprintf("%+.1f%%", compPct)
	}
}

func completionRatio(observed, target int) float64 {
	if target <= 0 {
		return 0
	}
	return float64(observed) / float64(target)
}

func primaryFailureOrNone(reason string) string {
	if reason == "" {
		return "none"
	}
	return reason
}

func exitCodeFromOutcome(outcome string) int {
	switch outcome {
	case "PASS_STRONG":
		return 0
	case "PASS_WEAK":
		return 1
	case "FAIL_NON_DETERMINISTIC":
		return 1
	case "FAIL_SLO_MISSED":
		return 1
	default:
		return 2
	}
}

func installTransparentRedirect() (func(), error) {
	rules := [][]string{
		{"-t", "nat", "-A", "OUTPUT", "-p", "tcp", "--dport", "80", "-j", "REDIRECT", "--to-ports", "19000"},
		{"-t", "nat", "-A", "OUTPUT", "-p", "tcp", "--dport", "443", "-j", "REDIRECT", "--to-ports", "19000"},
	}
	for _, args := range rules {
		if err := execCommand("iptables", args...); err != nil {
			return func() {}, err
		}
	}
	return func() {
		for i := len(rules) - 1; i >= 0; i-- {
			_ = execCommand("iptables", append([]string{"-t", "nat", "-D", "OUTPUT"}, rules[i][4:]...)...)
		}
	}, nil
}

func execCommand(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

func isExpectedShutdownErr(err error) bool {
	if err == nil {
		return false
	}
	if err == http.ErrServerClosed || errors.Is(err, net.ErrClosed) {
		return true
	}
	return strings.Contains(err.Error(), "use of closed network connection")
}

func replaySnapshotPath(dir string) string {
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, ".infernosim_last_run.json")
}

func loadReplaySnapshot(dir string) *ReplaySnapshot {
	b, err := os.ReadFile(replaySnapshotPath(dir))
	if err != nil {
		return nil
	}
	var s ReplaySnapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return nil
	}
	return &s
}

func saveReplaySnapshot(summary *ReplaySummary) {
	s := ReplaySnapshot{
		Timestamp:        time.Now().UTC(),
		Outcome:          summary.Outcome,
		Fanout:           summary.Fanout,
		AchievedRPS:      summary.AchievedRPS,
		OutboundObserved: summary.OutboundEventsObserved,
		OutboundTarget:   summary.TargetOutbound,
		MaxLatencyMS:     summary.MaxInjectedLatency.Milliseconds(),
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(replaySnapshotPath(summary.ArtifactDir), b, 0o600)
}

// ---------------------------------------------------------------------------
// infernosim record
// ---------------------------------------------------------------------------

func runRecord(args []string) int {
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:8080", "Listen address for inbound proxy (default: loopback; use 0.0.0.0 to expose externally)")
	outboundListen := fs.String("outbound-listen", "127.0.0.1:8084", "Forward-proxy address for capturing application dependencies (empty disables)")
	forward := fs.String("forward", "", "Backend host:port to forward to (required)")
	out := fs.String("out", "./incident", "Output directory for the incident bundle")
	env := fs.String("env", "", "Environment label (e.g. production, staging)")
	httpsMode := fs.String("https-mode", "tunnel", "HTTPS mode: tunnel or mitm")
	insecureUpstream := fs.Bool("insecure-upstream", false, "Skip TLS verification for upstream connections (UNSAFE)")
	mitmAllowHosts := fs.String("mitm-allow-hosts", "", "Comma-separated hostnames permitted to receive MITM certs (default: localhost only)")
	allowPrivate := fs.Bool("allow-private-destinations", false, "Allow outbound capture to reach loopback/private destinations (local development only)")
	captureSensitive := fs.Bool("capture-sensitive-data", false, "Store raw headers and bodies, including credentials and PII (UNSAFE)")
	privacyPolicyPath := fs.String("privacy-policy", "", "Privacy policy YAML for redaction and deterministic tokenization")
	appendLogs := fs.Bool("append", false, "Append to an existing incident bundle instead of requiring empty logs")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "record: %v\n", err)
		return 1
	}
	if *forward == "" {
		fmt.Fprintln(os.Stderr, "record: --forward host:port is required")
		return 1
	}

	if *insecureUpstream {
		fmt.Fprintln(os.Stderr, "\u26a0️  WARNING: --insecure-upstream disables TLS certificate verification. Never use in production.")
	}
	var privacyPolicy *privacy.Policy
	if *privacyPolicyPath != "" {
		loadedPolicy, loadErr := privacy.Load(*privacyPolicyPath)
		if loadErr != nil {
			fmt.Fprintf(os.Stderr, "record: privacy policy: %v\n", loadErr)
			return 1
		}
		privacyPolicy = loadedPolicy
	}

	if err := os.MkdirAll(*out, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "record: create output dir: %v\n", err)
		return 1
	}

	inboundLogPath := filepath.Join(*out, "inbound.log")
	outboundLogPath := filepath.Join(*out, "outbound.log")
	if !*appendLogs {
		for _, path := range []string{inboundLogPath, outboundLogPath} {
			if info, statErr := os.Stat(path); statErr == nil && info.Size() > 0 {
				fmt.Fprintf(os.Stderr, "record: %s already contains data; choose a new --out directory or pass --append\n", path)
				return 1
			}
		}
	}

	inboundLogger, err := event.NewLogger(inboundLogPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "record: open inbound log: %v\n", err)
		return 1
	}
	defer inboundLogger.Close()

	outboundLogger, err := event.NewLogger(outboundLogPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "record: open outbound log: %v\n", err)
		return 1
	}
	defer outboundLogger.Close()

	useMITM := *httpsMode == "mitm"
	var caStore *capture.CAStore
	if useMITM {
		caStore, err = capture.NewCAStore()
		if err != nil {
			fmt.Fprintf(os.Stderr, "record: CA store: %v\n", err)
			return 1
		}
		if *mitmAllowHosts != "" {
			caStore.AllowedHosts = strings.Split(*mitmAllowHosts, ",")
		}
	}

	ctx := &capture.ProxyContext{
		Logger:                   inboundLogger,
		CA:                       caStore,
		UseMITM:                  useMITM,
		AllowInsecureUpstream:    *insecureUpstream,
		AllowPrivateDestinations: *allowPrivate,
		CaptureSensitiveData:     *captureSensitive,
		Privacy:                  privacyPolicy,
	}

	targetURL := &url.URL{Scheme: "http", Host: *forward}
	inServer, err := capture.StartInboundProxy(*listen, targetURL, ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "record: start inbound proxy: %v\n", err)
		return 1
	}

	outCtx := &capture.ProxyContext{
		Logger:                   outboundLogger,
		CA:                       caStore,
		UseMITM:                  useMITM,
		AllowInsecureUpstream:    *insecureUpstream,
		AllowPrivateDestinations: *allowPrivate,
		CaptureSensitiveData:     *captureSensitive,
		Privacy:                  privacyPolicy,
	}
	var outServer *http.Server
	if strings.TrimSpace(*outboundListen) != "" {
		outServer, err = capture.StartForwardProxy(*outboundListen, outCtx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "record: start outbound capture: %v\n", err)
			return 1
		}
	}

	log.Printf("Recording | Inbound: %s → %s | Outbound proxy: %s", *listen, *forward, *outboundListen)
	if *outboundListen != "" {
		log.Printf("Configure the application with HTTP_PROXY=http://%s and HTTPS_PROXY=http://%s", *outboundListen, *outboundListen)
	}
	log.Printf("Press Ctrl-C to stop recording.")

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	_ = inServer.Close()
	if outServer != nil {
		_ = outServer.Close()
	}
	_ = inboundLogger.Close()
	_ = outboundLogger.Close()

	// Count captured events for metadata.
	inboundCount := countEvents(inboundLogPath, "InboundRequest")
	outboundCount := countEvents(outboundLogPath, "")

	host := *forward
	meta := replaydriver.IncidentMetadata{
		CapturedAt:    time.Now().UTC(),
		Env:           *env,
		Host:          host,
		Listen:        *listen,
		Forward:       *forward,
		InboundCount:  inboundCount,
		OutboundCount: outboundCount,
	}
	if err := replaydriver.WriteMetadata(*out, meta); err != nil {
		fmt.Fprintf(os.Stderr, "record: write incident.json: %v\n", err)
		return 1
	}

	fmt.Printf("\nIncident saved to %s\n", *out)
	fmt.Printf("  inbound events:  %d\n", inboundCount)
	fmt.Printf("  outbound events: %d\n", outboundCount)
	return 0
}

// countEvents counts JSONL lines in a log file, optionally filtered by event type.
func countEvents(path, eventType string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	count := 0
	for {
		var e event.Event
		if err := dec.Decode(&e); err != nil {
			break
		}
		if eventType == "" || e.Type == eventType {
			count++
		}
	}
	return count
}

// ---------------------------------------------------------------------------
// infernosim inspect
// ---------------------------------------------------------------------------

func runInspect(args []string) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil || fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "Usage: infernosim inspect <incident-dir>")
		return 1
	}
	dir := fs.Arg(0)

	bundle, err := replaydriver.OpenBundle(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "inspect: %v\n", err)
		return 1
	}

	result, err := replaydriver.InspectIncident(bundle.InboundLog)
	if err != nil {
		fmt.Fprintf(os.Stderr, "inspect: %v\n", err)
		return 1
	}

	if meta, err := bundle.ReadMetadata(); err == nil && !meta.CapturedAt.IsZero() {
		fmt.Printf("Captured: %s  Env: %s  Host: %s\n\n", meta.CapturedAt.Format(time.RFC3339), meta.Env, meta.Host)
	}

	replaydriver.PrintInspectResult(result)
	return 0
}

// ---------------------------------------------------------------------------
// infernosim verify
// ---------------------------------------------------------------------------

func runVerify(args []string) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil || fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "Usage: infernosim verify <incident-dir>")
		return 1
	}
	dir := fs.Arg(0)

	bundle, err := replaydriver.OpenBundle(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify: %v\n", err)
		return 1
	}

	result, err := replaydriver.VerifyIncident(bundle.InboundLog)
	if err != nil {
		fmt.Fprintf(os.Stderr, "verify: %v\n", err)
		return 1
	}

	replaydriver.PrintVerifyResult(result)

	if result.ReadinessScore < 60 {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// infernosim diff
// ---------------------------------------------------------------------------

func runDiff(args []string) int {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	positionalIncident := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positionalIncident = args[0]
		args = args[1:]
	}
	targetBase := fs.String("target", "http://localhost:8080", "Target base URL to replay against")
	maxWall := fs.Duration("max-wall-time", 60*time.Second, "Max wall-clock time for the replay run")
	allowWrites := fs.Bool("allow-writes", false, "Permit diff replay of POST/PUT/PATCH/DELETE requests")

	if err := fs.Parse(args); err != nil || (positionalIncident == "" && fs.NArg() < 1) {
		fmt.Fprintln(os.Stderr, "Usage: infernosim diff <incident-dir> [--target http://...]")
		return 1
	}
	dir := positionalIncident
	if dir == "" && fs.NArg() > 0 {
		dir = fs.Arg(0)
	}

	bundle, err := replaydriver.OpenBundle(dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "diff: %v\n", err)
		return 1
	}

	// If a replay.yaml exists, load target from it (CLI flag takes precedence if explicitly provided).
	if bundle.HasConfig() {
		cfg, err := replaydriver.LoadReplayConfig(bundle.ConfigPath)
		if err == nil && cfg.Target != "" && *targetBase == "http://localhost:8080" {
			*targetBase = cfg.Target
		}
	}

	// Start stub proxy for outbound calls if outbound.log exists
	if bundle.HasOutbound() {
		stub, err := stubproxy.New(bundle.OutboundLog, "", nil)
		if err == nil {
			server := &http.Server{Addr: ":8084", Handler: stub.Handler()}
			go func() {
				_ = server.ListenAndServe()
			}()
			defer server.Close()
			fmt.Printf("Started stub proxy for outbound calls on :8084 using %s\n", bundle.OutboundLog)
		}
	}

	events, err := replaydriver.LoadInboundEvents(bundle.InboundLog)
	if err != nil {
		fmt.Fprintf(os.Stderr, "diff: load events: %v\n", err)
		return 1
	}

	result, err := replaydriver.ReplayEvents(events, *targetBase, replaydriver.ReplayConfig{
		TimeScale:    1.0,
		Density:      1.0,
		MinGap:       2 * time.Millisecond,
		MaxWallClock: *maxWall,
		SafeMode:     !*allowWrites,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "diff: replay: %v\n", err)
		return 1
	}

	var diffs []*replaydriver.EventDiff
	for i, replayed := range result.ReplayedEvents {
		if i < len(events) {
			if d := replaydriver.CompareEvents(events[i], replayed, i+1); d != nil {
				diffs = append(diffs, d)
			}
		}
	}

	fmt.Printf("Diff Summary\n")
	fmt.Printf("------------\n")
	fmt.Printf("Requests replayed: %d\n", result.CompletedEvents)
	fmt.Printf("Divergences found: %d\n", len(diffs))
	if result.SafeModeSkipped > 0 {
		fmt.Printf("Safe-mode skipped: %d\n", result.SafeModeSkipped)
	}
	fmt.Println()
	replaydriver.PrintDiffs(diffs)

	if len(diffs) > 0 {
		return 1
	}
	return 0
}

// ---------------------------------------------------------------------------
// infernosim bundle
// ---------------------------------------------------------------------------

func runBundle(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: infernosim bundle <seal|open> [flags] <path>")
		return 1
	}
	switch args[0] {
	case "seal":
		fs := flag.NewFlagSet("bundle seal", flag.ContinueOnError)
		output := fs.String("out", "", "Encrypted .inferno output path")
		passphraseEnv := fs.String("passphrase-env", "INFERNOSIM_BUNDLE_PASSPHRASE", "Environment variable containing the bundle passphrase")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "Usage: infernosim bundle seal [--out incident.inferno] [--passphrase-env NAME] <incident-dir>")
			return 1
		}
		source := fs.Arg(0)
		if *output == "" {
			*output = strings.TrimSuffix(source, string(filepath.Separator)) + ".inferno"
		}
		passphrase, err := bundlePassphrase(*passphraseEnv)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bundle seal: %v\n", err)
			return 1
		}
		if err := bundlev2.SealDirectory(source, *output, passphrase); err != nil {
			fmt.Fprintf(os.Stderr, "bundle seal: %v\n", err)
			return 1
		}
		fmt.Printf("Encrypted incident bundle v2 written to %s\n", *output)
		return 0
	case "open":
		fs := flag.NewFlagSet("bundle open", flag.ContinueOnError)
		output := fs.String("out", "", "Empty directory for decrypted incident files")
		passphraseEnv := fs.String("passphrase-env", "INFERNOSIM_BUNDLE_PASSPHRASE", "Environment variable containing the bundle passphrase")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "Usage: infernosim bundle open [--out incident-dir] [--passphrase-env NAME] <incident.inferno>")
			return 1
		}
		source := fs.Arg(0)
		if *output == "" {
			*output = strings.TrimSuffix(source, filepath.Ext(source))
		}
		passphrase, err := bundlePassphrase(*passphraseEnv)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bundle open: %v\n", err)
			return 1
		}
		if err := bundlev2.OpenToDirectory(source, *output, passphrase); err != nil {
			fmt.Fprintf(os.Stderr, "bundle open: %v\n", err)
			return 1
		}
		fmt.Printf("Incident bundle opened into %s\n", *output)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "bundle: unknown operation %q (expected seal or open)\n", args[0])
		return 1
	}
}

func runContract(args []string) int {
	fs := flag.NewFlagSet("contract", flag.ContinueOnError)
	specPath := fs.String("spec", "", "OpenAPI 3.x contract path (required)")
	formats := fs.String("report-formats", "junit,sarif,html", "Comma-separated report formats")
	reportDir := fs.String("report-dir", "", "Report output directory")
	positionalIncident := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positionalIncident = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "contract: %v\n", err)
		return 2
	}
	if positionalIncident == "" && fs.NArg() > 0 {
		positionalIncident = fs.Arg(0)
	}
	if positionalIncident == "" || *specPath == "" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim contract <incident-dir> --spec openapi.yaml [--report-formats junit,sarif,html]")
		return 2
	}
	bundle, err := replaydriver.OpenBundle(positionalIncident)
	if err != nil {
		fmt.Fprintf(os.Stderr, "contract: %v\n", err)
		return 2
	}
	events, err := replaydriver.LoadInboundEvents(bundle.InboundLog)
	if err != nil {
		fmt.Fprintf(os.Stderr, "contract: %v\n", err)
		return 2
	}
	validator, err := contract.Load(*specPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "contract: %v\n", err)
		return 2
	}
	findings := validator.ValidateEvents(events, "baseline")
	outcome := "PASS_CONTRACT"
	if len(findings) > 0 {
		outcome = "FAIL_CONTRACT"
	}
	if *reportDir == "" {
		*reportDir = filepath.Join(positionalIncident, "reports")
	}
	written, err := reporting.WriteFormats(*reportDir, splitNonEmpty(*formats), reporting.Result{
		Tool:      "InfernoSIM",
		Outcome:   outcome,
		Summary:   fmt.Sprintf("%d event(s) checked; %d finding(s)", len(events), len(findings)),
		Generated: time.Now().UTC(),
		Findings:  findings,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "contract: write reports: %v\n", err)
		return 2
	}
	fmt.Printf("OpenAPI contract result: %s (%d event(s), %d finding(s))\n", outcome, len(events), len(findings))
	for _, path := range written {
		fmt.Printf("Report: %s\n", path)
	}
	if len(findings) > 0 {
		return 1
	}
	return 0
}

func runGenerate(args []string) int {
	fs := flag.NewFlagSet("generate", flag.ContinueOnError)
	openAPI := fs.String("openapi", "", "OpenAPI 3.x document")
	output := fs.String("out", "replay.generated.yaml", "Generated replay configuration")
	force := fs.Bool("force", false, "Replace an existing output file")
	protoFiles := multiFlag{}
	descriptorSets := multiFlag{}
	importPaths := multiFlag{}
	fs.Var(&protoFiles, "proto", "Protobuf source file (repeatable)")
	fs.Var(&descriptorSets, "descriptor-set", "Binary FileDescriptorSet (repeatable)")
	fs.Var(&importPaths, "import-path", "Protobuf import path (repeatable)")
	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "generate: %v\n", err)
		return 2
	}
	protobufMode := len(protoFiles) > 0 || len(descriptorSets) > 0
	if (*openAPI == "") == !protobufMode {
		fmt.Fprintln(os.Stderr, "Usage: infernosim generate (--openapi api.yaml | --proto service.proto | --descriptor-set api.binpb) --out replay.yaml")
		return 2
	}
	var (
		data []byte
		err  error
	)
	if *openAPI != "" {
		data, err = generator.FromOpenAPI(*openAPI)
	} else {
		cfg := grpcsim.Config{
			ProtoFiles:     absolutePaths(protoFiles),
			DescriptorSets: absolutePaths(descriptorSets),
			ImportPaths:    absolutePaths(importPaths),
		}
		data, err = generator.FromProtobuf(cfg)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "generate: %v\n", err)
		return 1
	}
	flags := os.O_CREATE | os.O_WRONLY
	if *force {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_EXCL
	}
	file, err := os.OpenFile(*output, flags, 0o600)
	if err != nil {
		fmt.Fprintf(os.Stderr, "generate: write %s: %v\n", *output, err)
		return 1
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		fmt.Fprintf(os.Stderr, "generate: write %s: %v\n", *output, err)
		return 1
	}
	if err := file.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "generate: close %s: %v\n", *output, err)
		return 1
	}
	fmt.Printf("Generated simulation: %s\n", *output)
	return 0
}

func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	listen := fs.String("listen", "127.0.0.1:19000", "HTTP(S)/gRPC stub proxy listen address")
	adminListen := fs.String("admin-listen", "127.0.0.1:19001", "Local control API listen address")
	configPath := fs.String("config", "", "Replay configuration (default: <incident>/replay.yaml)")
	observedLog := fs.String("observed-log", "", "Optional path for observed dependency calls")
	httpsStub := fs.Bool("https-stub", false, "Enable native HTTPS response stubbing")
	caDir := fs.String("stub-ca-dir", "", "Directory containing the HTTPS stub CA")
	allowHosts := fs.String("stub-mitm-allow-hosts", "", "Comma-separated HTTPS dependency hosts allowed for TLS stubbing")
	agentFault := fs.String("agent-fault", "", "Agent reliability fault ID to activate")
	agentCase := fs.String("agent-case", "", "Agent reliability case ID included in the deterministic proof")
	agentSchedule := fs.String("agent-schedule", "", "Named agent protocol-admission schedule")
	positionalIncident := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positionalIncident = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if positionalIncident == "" && fs.NArg() > 0 {
		positionalIncident = fs.Arg(0)
	}
	if positionalIncident == "" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim serve <incident-dir> [--listen 127.0.0.1:19000] [--admin-listen 127.0.0.1:19001]")
		return 2
	}
	server, err := simserver.New(simserver.Options{
		IncidentDir:     positionalIncident,
		ConfigPath:      *configPath,
		Listen:          *listen,
		AdminListen:     *adminListen,
		ObservedLog:     *observedLog,
		HTTPS:           *httpsStub,
		CADir:           *caDir,
		AllowHosts:      splitNonEmpty(*allowHosts),
		AgentFaultIDs:   splitNonEmpty(*agentFault),
		AgentScheduleID: *agentSchedule,
		AgentCaseID:     *agentCase,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}
	if err := server.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "serve: %v\n", err)
		return 1
	}
	fmt.Printf("InfernoSIM simulator ready | proxy=%s admin=%s\n", server.StubAddress(), server.AdminAddress())
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case <-stop:
	case err := <-server.Errors():
		fmt.Fprintf(os.Stderr, "serve: listener failed: %v\n", err)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Close(ctx)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Close(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "serve: shutdown: %v\n", err)
		return 1
	}
	return 0
}

func runTestgen(args []string) int {
	fs := flag.NewFlagSet("testgen", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	framework := fs.String("framework", testgen.FrameworkGoTestcontainers, "Harness: go-testcontainers, docker-compose, or github-actions")
	out := fs.String("out", "./infernosim-integration", "Output directory")
	image := fs.String("image", testgen.DefaultImage(version), "InfernoSIM container image")
	packageName := fs.String("package", "integration", "Go package for generated Testcontainers harness")
	profile := fs.String("profile", testgen.ProfileReplay, "Generation profile: replay or agent")
	force := fs.Bool("force", false, "Overwrite generated harness files")
	positionalIncident := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positionalIncident = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if positionalIncident == "" && fs.NArg() > 0 {
		positionalIncident = fs.Arg(0)
	}
	if positionalIncident == "" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim testgen <incident-dir> [--framework go-testcontainers] [--out ./integration]")
		return 2
	}
	result, err := testgen.Generate(testgen.Options{
		IncidentDir: positionalIncident,
		OutputDir:   *out,
		Framework:   *framework,
		Image:       *image,
		Package:     *packageName,
		Force:       *force,
		Profile:     *profile,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "testgen: %v\n", err)
		return 1
	}
	for _, path := range result.Files {
		fmt.Printf("Generated: %s\n", path)
	}
	return 0
}

func runAgentReliability(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: infernosim agent <cases|run|stress|explore|reproduce|minimize|compare|reduce|mcp|otel> ...")
		return 2
	}
	switch args[0] {
	case "explore":
		return runAgentExplore(args[1:])
	case "causal":
		return runAgentCausal(args[1:])
	case "reproduce":
		return runAgentReproduce(args[1:], false)
	case "minimize":
		return runAgentReproduce(args[1:], true)
	case "cases":
		return runAgentCases(args[1:])
	case "compare":
		return runAgentCompare(args[1:])
	case "reduce":
		return runAgentReduce(args[1:])
	case "run":
		return runAgentExecution(args[1:], false)
	case "stress":
		return runAgentExecution(args[1:], true)
	case "mcp":
		return runAgentMCP(args[1:])
	case "otel":
		return runAgentOTel(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "agent: unknown subcommand %q (expected cases, run, stress, explore, reproduce, minimize, compare, reduce, mcp, or otel)\n", args[0])
		return 2
	}
}

func runAgentOTel(args []string) int {
	if len(args) == 0 || args[0] != "import" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim agent otel import <incident-dir> --input otlp.json [--hash-content]")
		return 2
	}
	fs := flag.NewFlagSet("agent otel import", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	input := fs.String("input", "", "OpenTelemetry JSON or JSONL export")
	output := fs.String("output", "", "Normalized output (default: <incident>/agent-spans.jsonl)")
	hashContent := fs.Bool("hash-content", false, "Store SHA-256 hashes of prompt/tool content without storing raw values")
	incident, remaining := positionalBeforeFlags(args[1:])
	if err := fs.Parse(remaining); err != nil {
		return 2
	}
	if incident == "" && fs.NArg() > 0 {
		incident = fs.Arg(0)
	}
	if incident == "" || *input == "" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim agent otel import <incident-dir> --input otlp.json [--hash-content]")
		return 2
	}
	if _, err := replaydriver.OpenBundle(incident); err != nil {
		fmt.Fprintf(os.Stderr, "agent otel import: %v\n", err)
		return 1
	}
	if *output == "" {
		*output = filepath.Join(incident, "agent-spans.jsonl")
	}
	spans, err := agentotel.Import(agentotel.ImportOptions{InputPath: *input, OutputPath: *output, HashContent: *hashContent})
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent otel import: %v\n", err)
		return 1
	}
	fmt.Printf("Imported %d redacted agent span(s): %s\n", len(spans), *output)
	return 0
}

func runAgentMCP(args []string) int {
	if len(args) == 1 && args[0] == "connect" {
		if err := mcpproxy.Connect(context.Background(), os.Getenv("INFERNOSIM_MCP_ENDPOINT"), os.Getenv("INFERNOSIM_MCP_TOKEN"), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "MCP connector:", err)
			return 1
		}
		return 0
	}
	if len(args) == 0 || (args[0] != "record" && args[0] != "replay") {
		fmt.Fprintln(os.Stderr, "Usage: infernosim agent mcp <record|replay> ...")
		return 2
	}
	mode := args[0]
	flagArgs, command := splitCommand(args[1:])
	fs := flag.NewFlagSet("agent mcp "+mode, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "", "Replay configuration (default: <incident>/replay.yaml)")
	transcriptPath := fs.String("transcript", "", "MCP transcript path (default: <incident>/mcp.log)")
	fault := fs.String("fault", "", "Agent reliability fault ID to activate during replay")
	proofPath := fs.String("proof", "", "Optional private JSON path for the final agent ledger snapshot")
	reportDir := fs.String("report-dir", "", "Optional directory for MCP assertion JSON, JUnit, SARIF, and HTML")
	formats := fs.String("formats", "junit,sarif,html", "Comma-separated MCP assertion report formats")
	force := fs.Bool("force", false, "Overwrite an existing MCP transcript during record")
	incident, remaining := positionalBeforeFlags(flagArgs)
	if err := fs.Parse(remaining); err != nil {
		return 2
	}
	if incident == "" && fs.NArg() > 0 {
		incident = fs.Arg(0)
	}
	if incident == "" {
		fmt.Fprintf(os.Stderr, "Usage: infernosim agent mcp %s <incident-dir> [flags]", mode)
		if mode == "record" {
			fmt.Fprint(os.Stderr, " -- <mcp-server-command>")
		}
		fmt.Fprintln(os.Stderr)
		return 2
	}
	if *transcriptPath == "" {
		*transcriptPath = filepath.Join(incident, "mcp.log")
	}
	if mode == "record" {
		if len(command) == 0 {
			fmt.Fprintln(os.Stderr, "agent mcp record: an explicit MCP server command is required after --")
			return 2
		}
		if err := mcpproxy.RecordCommand(context.Background(), mcpproxy.RecordOptions{
			OutputPath: *transcriptPath, Command: command, Force: *force,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "agent mcp record: %v\n", err)
			return 1
		}
		return 0
	}
	if len(command) != 0 {
		fmt.Fprintln(os.Stderr, "agent mcp replay: no child command is accepted; replay is the MCP server")
		return 2
	}
	if *configPath == "" {
		*configPath = filepath.Join(incident, "replay.yaml")
	}
	config, err := replaydriver.LoadReplayConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent mcp replay: %v\n", err)
		return 1
	}
	if !config.Agent.Enabled || !config.Agent.Adapters.MCP {
		fmt.Fprintln(os.Stderr, "agent mcp replay: replay.yaml must enable agent.enabled and agent.adapters.mcp")
		return 1
	}
	activeFaults := splitNonEmpty(*fault)
	engine, err := agentreliability.NewEngine(config.Agent, activeFaults)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent mcp replay: %v\n", err)
		return 1
	}
	replayContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	started := time.Now()
	replayErr := mcpproxy.Replay(mcpproxy.ReplayOptions{Context: replayContext, TranscriptPath: *transcriptPath, Engine: engine})
	duration := time.Since(started)
	snapshot := engine.Snapshot()
	if *proofPath != "" {
		if err := agentrunner.WriteJSON(*proofPath, snapshot); err != nil {
			fmt.Fprintf(os.Stderr, "agent mcp replay: write proof: %v\n", err)
			return 1
		}
	}
	assertions := agentreliability.Evaluate(config.Agent, snapshot, false, duration)
	var failures []string
	if replayErr != nil {
		failures = append(failures, replayErr.Error())
	}
	for _, assertion := range assertions {
		if !assertion.Passed {
			failures = append(failures, assertion.ID+": "+assertion.Message)
		}
	}
	applied := make(map[string]bool)
	for _, faultID := range snapshot.AppliedFaults {
		applied[faultID] = true
	}
	for _, faultID := range activeFaults {
		if !applied[faultID] {
			failures = append(failures, "selected fault was not triggered: "+faultID)
		}
	}
	caseHash := agentreliability.StableHash(struct {
		Transcript string
		Faults     []string
	}{filepath.Base(*transcriptPath), activeFaults})
	plannedCase := agentreliability.Case{ID: "mcp_" + caseHash[:16], Description: "MCP stdio baseline"}
	if len(activeFaults) > 0 {
		plannedCase.FaultID = strings.Join(activeFaults, ",")
		plannedCase.Description = "MCP stdio faults: " + plannedCase.FaultID
		plannedCase.Category = "custom"
		plannedCase.Severity = "medium"
		if len(activeFaults) == 1 {
			for _, configuredFault := range config.Agent.Faults {
				if configuredFault.ID == activeFaults[0] {
					plannedCase.Description = configuredFault.Description
					plannedCase.Category = configuredFault.Category
					plannedCase.Severity = configuredFault.Severity
					break
				}
			}
		}
	}
	runResult := agentrunner.Result{
		Version: 1, Case: plannedCase, Passed: len(failures) == 0, Duration: duration,
		Simulator: snapshot, Assertions: assertions, Failure: strings.Join(failures, "; "),
	}
	if *reportDir != "" {
		results := []agentrunner.Result{runResult}
		if err := agentrunner.WriteJSON(filepath.Join(*reportDir, "infernosim-mcp-results.json"), results); err != nil {
			fmt.Fprintf(os.Stderr, "agent mcp replay: write results: %v\n", err)
			return 1
		}
		if err := agentrunner.WriteJSON(filepath.Join(*reportDir, "infernosim-agent-surface.json"), agentrunner.ReliabilitySurface(results)); err != nil {
			fmt.Fprintf(os.Stderr, "agent mcp replay: write surface: %v\n", err)
			return 1
		}
		if _, err := reporting.WriteFormats(*reportDir, splitNonEmpty(*formats), agentrunner.ReportingResult(results)); err != nil {
			fmt.Fprintf(os.Stderr, "agent mcp replay: write reports: %v\n", err)
			return 1
		}
	}
	if !runResult.Passed {
		fmt.Fprintf(os.Stderr, "agent mcp replay: %s\n", runResult.Failure)
		return 1
	}
	return 0
}

func runAgentCases(args []string) int {
	fs := flag.NewFlagSet("agent cases", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "", "Replay configuration (default: <incident>/replay.yaml)")
	seed := fs.Int64("seed", 0, "Deterministic case-planning seed")
	budget := fs.Int("budget", 100, "Maximum number of cases including the baseline")
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON")
	incident, remaining := positionalBeforeFlags(args)
	if err := fs.Parse(remaining); err != nil {
		return 2
	}
	if incident == "" && fs.NArg() > 0 {
		incident = fs.Arg(0)
	}
	if incident == "" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim agent cases <incident-dir> [--seed 42] [--budget 100]")
		return 2
	}
	prepared, err := agentrunner.Prepare(incident, *configPath, *seed, *budget, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agent cases: %v\n", err)
		return 1
	}
	if *asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(prepared.Cases); err != nil {
			fmt.Fprintf(os.Stderr, "agent cases: %v\n", err)
			return 1
		}
		return 0
	}
	for _, plannedCase := range prepared.Cases {
		fault := strings.Join(plannedCase.ActiveFaults(), "+")
		category := plannedCase.Category
		severity := plannedCase.Severity
		if plannedCase.Baseline() {
			fault = "baseline"
			category = "baseline"
			severity = "-"
		}
		if plannedCase.ScheduleID != "" {
			fault += " schedule=" + plannedCase.ScheduleID
		}
		fmt.Printf("%s  %-24s  %-24s  %-8s  %s\n", plannedCase.ID, fault, category, severity, plannedCase.Description)
	}
	return 0
}

func runAgentExecution(args []string, stress bool) int {
	flagArgs, command := splitCommand(args)
	fsName := "agent run"
	if stress {
		fsName = "agent stress"
	}
	fs := flag.NewFlagSet(fsName, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "", "Replay configuration (default: <incident>/replay.yaml)")
	caseValue := fs.String("case", "baseline", "Case ID or fault ID (agent run only)")
	seed := fs.Int64("seed", 0, "Deterministic case-planning seed")
	budget := fs.Int("budget", 100, "Maximum number of stress cases including the baseline")
	timeoutValue := fs.String("timeout", agentrunner.DefaultTimeout.String(), "Maximum time for each agent command")
	reportDir := fs.String("report-dir", "./infernosim-agent-report", "Directory for JSON, JUnit, SARIF, and HTML results")
	formats := fs.String("formats", "junit,sarif,html", "Comma-separated report formats")
	outputLimit := fs.Int("output-limit", agentrunner.DefaultOutputLimit, "Maximum captured stdout and stderr bytes per stream")
	restartAfterCall := fs.Int("restart-after-call", 0, "Kill and restart the agent once before response delivery at this exchange (0 disables)")
	stateFlags := registerStateFlags(fs)
	liveFlags := registerRecoveryFlags(fs)
	incident, remaining := positionalBeforeFlags(flagArgs)
	if err := fs.Parse(remaining); err != nil {
		return 2
	}
	if incident == "" && fs.NArg() > 0 {
		incident = fs.Arg(0)
	}
	if incident == "" || len(command) == 0 {
		fmt.Fprintf(os.Stderr, "Usage: infernosim %s <incident-dir> [flags] -- <agent-command> [args...]\n", map[bool]string{true: "agent stress", false: "agent run"}[stress])
		return 2
	}
	stateCheck, err := stateFlags.options()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	live, err := liveFlags.options()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if stress && live != nil {
		fmt.Fprintln(os.Stderr, "live recovery is an agent run option; validate the captured branch before deterministic stress/exploration")
		return 2
	}
	timeout, err := time.ParseDuration(*timeoutValue)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: invalid timeout: %v\n", fsName, err)
		return 2
	}
	prepared, err := agentrunner.Prepare(incident, *configPath, *seed, *budget, true)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", fsName, err)
		return 1
	}
	cases := prepared.Cases
	if !stress {
		selected, resolveErr := agentrunner.ResolveCase(cases, *caseValue)
		if resolveErr != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", fsName, resolveErr)
			return 2
		}
		cases = []agentreliability.Case{selected}
	}
	results := make([]agentrunner.Result, 0, len(cases))
	for _, plannedCase := range cases {
		fmt.Printf("Running %s (%s)...\n", plannedCase.ID, plannedCase.Description)
		result, runErr := agentrunner.Run(context.Background(), agentrunner.Options{
			LiveRecovery: live,
			IncidentDir:  incident, ConfigPath: prepared.ConfigPath, Case: plannedCase,
			Command: command, Timeout: timeout, OutputLimit: *outputLimit,
			RestartAfterCall: *restartAfterCall, StateCheck: stateCheck,
		})
		if runErr != nil {
			fmt.Fprintf(os.Stderr, "%s: %s: %v\n", fsName, plannedCase.ID, runErr)
			return 1
		}
		results = append(results, result)
		for _, assertion := range result.Assertions {
			fmt.Printf("  %s %s: %s\n", assertion.Coverage, assertion.ID, assertion.Message)
		}
		if result.Passed {
			fmt.Printf("PASS %s %s\n", plannedCase.ID, result.Duration.Round(time.Millisecond))
		} else {
			fmt.Printf("FAIL %s %s: %s\n", plannedCase.ID, result.Duration.Round(time.Millisecond), result.Failure)
			if result.Process.Stderr != "" {
				fmt.Fprintf(os.Stderr, "%s", result.Process.Stderr)
			}
		}
	}
	if err := os.MkdirAll(*reportDir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "%s: create report directory: %v\n", fsName, err)
		return 1
	}
	jsonPath := filepath.Join(*reportDir, "infernosim-agent-results.json")
	if err := agentrunner.WriteJSON(jsonPath, results); err != nil {
		fmt.Fprintf(os.Stderr, "%s: write results: %v\n", fsName, err)
		return 1
	}
	surfacePath := filepath.Join(*reportDir, "infernosim-agent-surface.json")
	if err := agentrunner.WriteJSON(surfacePath, agentrunner.ReliabilitySurface(results)); err != nil {
		fmt.Fprintf(os.Stderr, "%s: write reliability surface: %v\n", fsName, err)
		return 1
	}
	report := agentrunner.ReportingResult(results)
	written, err := reporting.WriteFormats(*reportDir, splitNonEmpty(*formats), report)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: write reports: %v\n", fsName, err)
		return 1
	}
	fmt.Printf("Results: %s\n", jsonPath)
	fmt.Printf("Surface: %s\n", surfacePath)
	for _, path := range written {
		fmt.Printf("Report: %s\n", path)
	}
	if strings.HasPrefix(report.Outcome, "FAIL") {
		return 1
	}
	return 0
}

func positionalBeforeFlags(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func splitCommand(args []string) ([]string, []string) {
	for index, value := range args {
		if value == "--" {
			return args[:index], args[index+1:]
		}
	}
	return args, nil
}

func runHeal(args []string) int {
	fs := flag.NewFlagSet("heal", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "", "Existing replay configuration (default: <incident>/replay.yaml)")
	out := fs.String("out", "", "Proposed replay configuration (default: <incident>/replay.proposed.yaml)")
	reportDir := fs.String("report-dir", "", "Healing JSON and HTML report directory")
	minimumSamples := fs.Int("min-samples", 3, "Minimum observations required before proposing a rule")
	minimumConfidence := fs.Float64("min-confidence", 0.95, "Minimum proposal confidence between 0 and 1")
	apply := fs.Bool("apply", false, "Apply the accepted proposal to replay.yaml after writing a .bak backup")
	force := fs.Bool("force", false, "Overwrite an existing proposed output file")
	samples := multiFlag{}
	fs.Var(&samples, "sample", "Additional incident directory used as a healing observation (repeatable)")
	positionalIncident := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positionalIncident = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if positionalIncident == "" && fs.NArg() > 0 {
		positionalIncident = fs.Arg(0)
	}
	if positionalIncident == "" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim heal <incident-dir> [--sample another-incident] [--out replay.proposed.yaml]")
		return 2
	}
	incidents := append([]string{positionalIncident}, samples...)
	result, err := heal.Run(heal.Options{
		IncidentDirs:   incidents,
		ConfigPath:     *configPath,
		OutputPath:     *out,
		ReportDir:      *reportDir,
		MinimumSamples: *minimumSamples,
		MinimumScore:   *minimumConfidence,
		Apply:          *apply,
		Force:          *force,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "heal: %v\n", err)
		fmt.Fprintf(os.Stderr, "Healing result: accepted=%d rejected=%d ambiguities=%d\n", result.Accepted, result.Rejected, result.Ambiguities)
		return 1
	}
	fmt.Printf("Healing result: accepted=%d rejected=%d ambiguities=%d\n", result.Accepted, result.Rejected, result.Ambiguities)
	fmt.Printf("Proposed config: %s\n", result.OutputPath)
	if result.AppliedPath != "" {
		fmt.Printf("Applied config: %s (backup: %s)\n", result.AppliedPath, result.BackupPath)
	}
	return 0
}

type kafkaAuthFlags struct {
	tls           *bool
	caFile        *string
	clientCert    *string
	clientKey     *string
	saslMechanism *string
	saslUsername  *string
	saslPassEnv   *string
}

func addKafkaAuthFlags(fs *flag.FlagSet) kafkaAuthFlags {
	return kafkaAuthFlags{
		tls:           fs.Bool("tls", false, "Use TLS 1.2+ for broker connections"),
		caFile:        fs.String("ca-file", "", "PEM CA file for broker verification"),
		clientCert:    fs.String("client-cert", "", "PEM client certificate for mTLS"),
		clientKey:     fs.String("client-key", "", "PEM client key for mTLS"),
		saslMechanism: fs.String("sasl-mechanism", "", "SASL mechanism: plain, scram-sha-256, or scram-sha-512"),
		saslUsername:  fs.String("sasl-username", "", "SASL username"),
		saslPassEnv:   fs.String("sasl-password-env", "", "Environment variable containing the SASL password"),
	}
}

func (flags kafkaAuthFlags) value() (kafkasim.Auth, error) {
	password := ""
	if *flags.saslPassEnv != "" {
		var ok bool
		password, ok = os.LookupEnv(*flags.saslPassEnv)
		if !ok {
			return kafkasim.Auth{}, fmt.Errorf("environment variable %s is not set", *flags.saslPassEnv)
		}
	}
	if *flags.saslMechanism != "" && (*flags.saslUsername == "" || *flags.saslPassEnv == "") {
		return kafkasim.Auth{}, fmt.Errorf("SASL requires --sasl-username and --sasl-password-env")
	}
	return kafkasim.Auth{
		TLS: *flags.tls, CAFile: *flags.caFile, ClientCert: *flags.clientCert, ClientKey: *flags.clientKey,
		SASLMechanism: *flags.saslMechanism, Username: *flags.saslUsername, Password: password,
	}, nil
}

func runKafka(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Usage: infernosim kafka <capture|replay|validate> [flags]")
		return 2
	}
	switch args[0] {
	case "capture":
		return runKafkaCapture(args[1:])
	case "replay":
		return runKafkaReplay(args[1:])
	case "validate":
		return runKafkaValidate(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "kafka: unknown subcommand %q\n", args[0])
		return 2
	}
}

func runKafkaCapture(args []string) int {
	fs := flag.NewFlagSet("kafka capture", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	brokers := fs.String("brokers", "127.0.0.1:9092", "Comma-separated Kafka-compatible broker addresses")
	topics := fs.String("topics", "", "Comma-separated topics to capture")
	out := fs.String("out", "./incident/messages.log", "Message incident log")
	maxMessages := fs.Int("max-messages", 0, "Stop after this many messages (0 waits for timeout or signal)")
	duration := fs.Duration("duration", 0, "Maximum capture duration (0 waits for signal)")
	fromBeginning := fs.Bool("from-beginning", false, "Start from the earliest retained offsets")
	privacyPath := fs.String("privacy-policy", "", "Privacy policy for message key, headers, and JSON payload")
	captureSensitive := fs.Bool("capture-sensitive-data", false, "Store raw message keys, headers, and payloads without a privacy policy (UNSAFE)")
	direction := fs.String("direction", "publish", "Relationship to the application: publish or consume")
	authFlags := addKafkaAuthFlags(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*topics) == "" {
		fmt.Fprintln(os.Stderr, "kafka capture: --topics is required")
		return 2
	}
	auth, err := authFlags.value()
	if err != nil {
		fmt.Fprintf(os.Stderr, "kafka capture: %v\n", err)
		return 2
	}
	var policy *privacy.Policy
	if *privacyPath != "" {
		policy, err = privacy.Load(*privacyPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "kafka capture: %v\n", err)
			return 2
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *duration)
		defer cancel()
	}
	result, err := kafkasim.Capture(ctx, kafkasim.CaptureOptions{
		Brokers: splitNonEmpty(*brokers), Topics: splitNonEmpty(*topics), OutputPath: *out,
		MaxMessages: *maxMessages, FromBeginning: *fromBeginning, Privacy: policy, Auth: auth,
		AllowSensitive: *captureSensitive, Direction: *direction,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "kafka capture: %v\n", err)
		return 1
	}
	fmt.Printf("Kafka capture complete: messages=%d topics=%d output=%s\n", result.Captured, len(result.Topics), *out)
	return 0
}

func runKafkaReplay(args []string) int {
	fs := flag.NewFlagSet("kafka replay", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	brokers := fs.String("brokers", "127.0.0.1:9092", "Comma-separated Kafka-compatible broker addresses")
	input := fs.String("input", "", "messages.log path or incident directory")
	asyncAPIPath := fs.String("asyncapi", "", "AsyncAPI 3.x contract validated before producing")
	timeScale := fs.Float64("time-scale", 0, "Captured timing multiplier (0 emits without captured gaps)")
	topicPrefix := fs.String("topic-prefix", "", "Prefix applied to replay topics for isolation")
	delay := fs.Duration("delay", 0, "Deterministic delay before every produced message")
	dropEvery := fs.Int("drop-every", 0, "Drop every Nth planned message")
	duplicateEvery := fs.Int("duplicate-every", 0, "Duplicate every Nth planned message")
	poisonEvery := fs.Int("poison-every", 0, "Replace every Nth planned payload with invalid JSON")
	reorderWindow := fs.Int("reorder-window", 0, "Reverse messages inside deterministic windows of N")
	timeout := fs.Duration("timeout", 2*time.Minute, "Maximum replay duration")
	reportFormats := fs.String("report-formats", "junit,sarif,html", "Comma-separated report formats")
	reportDir := fs.String("report-dir", "", "Report and proof directory")
	authFlags := addKafkaAuthFlags(fs)
	positional := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positional = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	formats, err := validatedReportFormats(*reportFormats)
	if err != nil {
		fmt.Fprintf(os.Stderr, "kafka replay: %v\n", err)
		return 2
	}
	if *timeout <= 0 {
		fmt.Fprintln(os.Stderr, "kafka replay: --timeout must be positive")
		return 2
	}
	if *input == "" {
		*input = positional
	}
	resolvedInput, err := resolveMessageLog(*input)
	if err != nil {
		fmt.Fprintf(os.Stderr, "kafka replay: %v\n", err)
		return 2
	}
	if *reportDir == "" {
		*reportDir = filepath.Join(filepath.Dir(resolvedInput), "reports")
	}
	auth, err := authFlags.value()
	if err != nil {
		fmt.Fprintf(os.Stderr, "kafka replay: %v\n", err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	result, replayErr := kafkasim.Replay(ctx, kafkasim.ReplayOptions{
		Brokers: splitNonEmpty(*brokers), InputPath: resolvedInput, AsyncAPI: *asyncAPIPath,
		TimeScale: *timeScale, TopicPrefix: *topicPrefix, Auth: auth,
		Faults: kafkasim.Faults{Delay: *delay, DropEvery: *dropEvery, DuplicateEvery: *duplicateEvery, PoisonEvery: *poisonEvery, ReorderWindow: *reorderWindow},
	})
	outcome := "PASS"
	summary := fmt.Sprintf("produced %d of %d captured messages", result.Produced, result.Loaded)
	if replayErr != nil {
		outcome = "FAIL_KAFKA_REPLAY"
		summary = replayErr.Error()
	}
	if _, err := reporting.WriteFormats(*reportDir, formats, reporting.Result{
		Tool: "InfernoSIM Kafka", Outcome: outcome, Summary: summary, Generated: time.Now().UTC(), Findings: result.Findings,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "kafka replay: write reports: %v\n", err)
		return 1
	}
	proofData, _ := json.MarshalIndent(result, "", "  ")
	if err := reporting.WritePrivateFile(filepath.Join(*reportDir, "infernosim-kafka-proof.json"), append(proofData, '\n')); err != nil {
		fmt.Fprintf(os.Stderr, "kafka replay: write proof: %v\n", err)
		return 1
	}
	if replayErr != nil {
		fmt.Fprintf(os.Stderr, "kafka replay: %v\n", replayErr)
		return 1
	}
	fmt.Printf("Kafka replay complete: loaded=%d produced=%d dropped=%d duplicated=%d poisoned=%d fingerprint=%s\n",
		result.Loaded, result.Produced, result.Dropped, result.Duplicated, result.Poisoned, result.Fingerprint)
	return 0
}

func runKafkaValidate(args []string) int {
	fs := flag.NewFlagSet("kafka validate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asyncAPIPath := fs.String("asyncapi", "", "AsyncAPI 3.x contract (required)")
	reportFormats := fs.String("report-formats", "junit,sarif,html", "Comma-separated report formats")
	reportDir := fs.String("report-dir", "", "Report directory")
	positional := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positional = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	formats, err := validatedReportFormats(*reportFormats)
	if err != nil {
		fmt.Fprintf(os.Stderr, "kafka validate: %v\n", err)
		return 2
	}
	if positional == "" || *asyncAPIPath == "" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim kafka validate <incident-or-messages.log> --asyncapi asyncapi.yaml")
		return 2
	}
	input, err := resolveMessageLog(positional)
	if err != nil {
		fmt.Fprintf(os.Stderr, "kafka validate: %v\n", err)
		return 2
	}
	records, err := message.Load(input)
	if err != nil {
		fmt.Fprintf(os.Stderr, "kafka validate: %v\n", err)
		return 2
	}
	validator, err := asyncapi.Load(*asyncAPIPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "kafka validate: %v\n", err)
		return 2
	}
	findings := validator.Validate(records)
	if *reportDir == "" {
		*reportDir = filepath.Join(filepath.Dir(input), "reports")
	}
	outcome := "PASS"
	if len(findings) > 0 {
		outcome = "FAIL_CONTRACT_DRIFT"
	}
	written, err := reporting.WriteFormats(*reportDir, formats, reporting.Result{
		Tool: "InfernoSIM AsyncAPI", Outcome: outcome,
		Summary: fmt.Sprintf("validated %d messages with %d finding(s)", len(records), len(findings)), Findings: findings,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "kafka validate: %v\n", err)
		return 2
	}
	for _, path := range written {
		fmt.Printf("Report: %s\n", path)
	}
	if len(findings) > 0 {
		fmt.Printf("AsyncAPI validation failed: %d finding(s)\n", len(findings))
		return 1
	}
	fmt.Printf("AsyncAPI validation passed: %d messages\n", len(records))
	return 0
}

func resolveMessageLog(input string) (string, error) {
	if input == "" {
		return "", fmt.Errorf("messages.log path or incident directory is required")
	}
	info, err := os.Stat(input)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		input = filepath.Join(input, "messages.log")
	}
	if info, err = os.Stat(input); err != nil || info.IsDir() {
		return "", fmt.Errorf("message log %s is unavailable", input)
	}
	return input, nil
}

func runWorkflow(args []string) int {
	if len(args) == 0 || args[0] != "verify" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim workflow verify <incident-dir> [--config replay.yaml] [--report-formats junit,sarif,html]")
		return 2
	}
	fs := flag.NewFlagSet("workflow verify", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "", "Replay configuration containing workflows")
	reportFormats := fs.String("report-formats", "junit,sarif,html", "Comma-separated report formats")
	reportDir := fs.String("report-dir", "", "Report directory")
	positional := ""
	remaining := args[1:]
	if len(remaining) > 0 && !strings.HasPrefix(remaining[0], "-") {
		positional = remaining[0]
		remaining = remaining[1:]
	}
	if err := fs.Parse(remaining); err != nil {
		return 2
	}
	formats, err := validatedReportFormats(*reportFormats)
	if err != nil {
		fmt.Fprintf(os.Stderr, "workflow verify: %v\n", err)
		return 2
	}
	if positional == "" {
		fmt.Fprintln(os.Stderr, "workflow verify: incident directory is required")
		return 2
	}
	if *configPath == "" {
		*configPath = filepath.Join(positional, "replay.yaml")
	}
	config, err := replaydriver.LoadReplayConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "workflow verify: %v\n", err)
		return 2
	}
	if len(config.Workflows) == 0 {
		fmt.Fprintln(os.Stderr, "workflow verify: replay configuration contains no workflows")
		return 2
	}
	findings, err := workflow.VerifyIncident(positional, config.Workflows)
	if err != nil {
		fmt.Fprintf(os.Stderr, "workflow verify: %v\n", err)
		return 2
	}
	if *reportDir == "" {
		*reportDir = filepath.Join(positional, "reports")
	}
	outcome := "PASS"
	if len(findings) > 0 {
		outcome = "FAIL_WORKFLOW_DRIFT"
	}
	written, err := reporting.WriteFormats(*reportDir, formats, reporting.Result{
		Tool: "InfernoSIM Workflow", Outcome: outcome,
		Summary: fmt.Sprintf("verified %d workflow(s) with %d finding(s)", len(config.Workflows), len(findings)), Findings: findings,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "workflow verify: write reports: %v\n", err)
		return 2
	}
	for _, path := range written {
		fmt.Printf("Report: %s\n", path)
	}
	if len(findings) > 0 {
		fmt.Printf("Workflow verification failed: %d finding(s)\n", len(findings))
		return 1
	}
	fmt.Printf("Workflow verification passed: %d workflow(s)\n", len(config.Workflows))
	return 0
}

func absolutePaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		absolute, err := filepath.Abs(path)
		if err != nil {
			out = append(out, path)
			continue
		}
		out = append(out, absolute)
	}
	return out
}

func runLint(args []string) int {
	fs := flag.NewFlagSet("lint", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "Usage: infernosim lint [--json] <replay.yaml>")
		return 2
	}
	result, err := simlint.File(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "lint: %v\n", err)
		return 2
	}
	if *asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(result); err != nil {
			fmt.Fprintf(os.Stderr, "lint: %v\n", err)
			return 2
		}
	} else {
		for _, diagnostic := range result.Diagnostics {
			fmt.Printf("%s %s %s: %s\n", strings.ToUpper(diagnostic.Level), diagnostic.Code, diagnostic.Location, diagnostic.Message)
		}
		fmt.Printf("Lint result: %d error(s), %d warning(s)\n", result.ErrorCount(), result.WarningCount())
	}
	if result.ErrorCount() > 0 {
		return 1
	}
	return 0
}

type explainRequest struct {
	Method  string              `json:"method"`
	URL     string              `json:"url"`
	Headers map[string][]string `json:"headers"`
	Body    string              `json:"body"`
	BodyB64 string              `json:"body_base64"`
}

func runMatch(args []string) int {
	if len(args) == 0 || args[0] != "explain" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim match explain <incident-dir> --request request.json [--config replay.yaml] [--json]")
		return 2
	}
	fs := flag.NewFlagSet("match explain", flag.ContinueOnError)
	requestPath := fs.String("request", "", "JSON request fixture")
	configPath := fs.String("config", "", "Replay configuration (default: <incident>/replay.yaml)")
	asJSON := fs.Bool("json", false, "Emit machine-readable JSON")
	positionalIncident := ""
	remaining := args[1:]
	if len(remaining) > 0 && !strings.HasPrefix(remaining[0], "-") {
		positionalIncident = remaining[0]
		remaining = remaining[1:]
	}
	if err := fs.Parse(remaining); err != nil {
		fmt.Fprintf(os.Stderr, "match explain: %v\n", err)
		return 2
	}
	if positionalIncident == "" && fs.NArg() > 0 {
		positionalIncident = fs.Arg(0)
	}
	if positionalIncident == "" || *requestPath == "" {
		fmt.Fprintln(os.Stderr, "Usage: infernosim match explain <incident-dir> --request request.json [--config replay.yaml] [--json]")
		return 2
	}
	requestData, err := os.ReadFile(*requestPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "match explain: %v\n", err)
		return 2
	}
	var fixture explainRequest
	if err := json.Unmarshal(requestData, &fixture); err != nil {
		fmt.Fprintf(os.Stderr, "match explain: decode request fixture: %v\n", err)
		return 2
	}
	if fixture.Method == "" || fixture.URL == "" || (fixture.Body != "" && fixture.BodyB64 != "") {
		fmt.Fprintln(os.Stderr, "match explain: request requires method and url and may set only one body form")
		return 2
	}
	body := []byte(fixture.Body)
	if fixture.BodyB64 != "" {
		body, err = base64.StdEncoding.DecodeString(fixture.BodyB64)
		if err != nil {
			fmt.Fprintf(os.Stderr, "match explain: body_base64: %v\n", err)
			return 2
		}
	}
	parsed, err := url.Parse(fixture.URL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		fmt.Fprintln(os.Stderr, "match explain: request URL must be absolute")
		return 2
	}
	request := &http.Request{
		Method: fixture.Method,
		URL:    parsed,
		Host:   parsed.Host,
		Header: http.Header(fixture.Headers),
		Body:   io.NopCloser(bytes.NewReader(body)),
	}
	var matchingConfig matcher.Config
	if *configPath == "" {
		candidate := filepath.Join(positionalIncident, "replay.yaml")
		if _, statErr := os.Stat(candidate); statErr == nil {
			*configPath = candidate
		}
	}
	if *configPath != "" {
		config, loadErr := replaydriver.LoadReplayConfig(*configPath)
		if loadErr != nil {
			fmt.Fprintf(os.Stderr, "match explain: %v\n", loadErr)
			return 2
		}
		matchingConfig = config.Matching
	}
	semanticMatcher, err := matcher.New(matchingConfig)
	if err != nil {
		fmt.Fprintf(os.Stderr, "match explain: %v\n", err)
		return 2
	}
	events, err := stubproxy.LoadOutboundEvents(filepath.Join(positionalIncident, "outbound.log"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "match explain: %v\n", err)
		return 2
	}
	explanations := semanticMatcher.Explain(events, request, body)
	if *asJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		_ = encoder.Encode(explanations)
	} else {
		for _, explanation := range explanations {
			status := "MISS"
			detail := explanation.Reason
			if explanation.Matched {
				status = "MATCH"
				detail = "all configured predicates satisfied"
			}
			fmt.Printf("%s [%d] %s %s — %s\n", status, explanation.Index, explanation.Method, explanation.URL, detail)
		}
	}
	for _, explanation := range explanations {
		if explanation.Matched {
			return 0
		}
	}
	return 1
}

func bundlePassphrase(environmentVariable string) ([]byte, error) {
	if strings.TrimSpace(environmentVariable) == "" {
		return nil, fmt.Errorf("passphrase environment variable name is required")
	}
	value, exists := os.LookupEnv(environmentVariable)
	if !exists || value == "" {
		return nil, fmt.Errorf("environment variable %s is empty or unset", environmentVariable)
	}
	return []byte(value), nil
}
