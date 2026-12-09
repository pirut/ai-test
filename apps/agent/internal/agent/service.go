package agent

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jrbussard/showroom-signage/apps/agent/internal/config"
	"github.com/jrbussard/showroom-signage/apps/agent/internal/health"
	"github.com/jrbussard/showroom-signage/apps/agent/internal/local"
	"github.com/jrbussard/showroom-signage/apps/agent/internal/remote"
	"github.com/jrbussard/showroom-signage/apps/agent/internal/state"
	"github.com/jrbussard/showroom-signage/apps/agent/internal/systemdnotify"
)

const screenshotPath = "/tmp/showroom-screenshot.jpg"
const credentialRefreshWindow = time.Hour
const initialPlayableAssetTarget = 2
const hydrationBatchSize = 1
const transientAssetRetryBaseDelay = 5 * time.Minute
const transientAssetRetryMaxDelay = time.Hour
const unavailableAssetRetryDelay = 24 * time.Hour

type hydrationFailure struct {
	attempts    int
	nextAttempt time.Time
	// message is the last failure in words the dashboard can show.
	message string
}

func applianceDescriptor(systemBundles bool) map[string]interface{} {
	capabilities := []string{
		"appliance_telemetry",
		"app_slot_rollback",
		"leased_commands",
		"network_rotation",
		"signed_releases",
		"staged_rollouts",
		"transactional_content",
	}
	if systemBundles {
		// Installs signed A/B OS bundles sent as a release's systemUrl.
		capabilities = append(capabilities, "system_bundles")
	}
	return map[string]interface{}{
		"generation":      "showroom-appliance-v2",
		"protocolVersion": 2,
		"capabilities":    capabilities,
	}
}

type Service struct {
	config            config.Config
	client            *remote.Client
	store             *state.Store
	start             time.Time
	hydrationMu       sync.Mutex
	hydrationFailures map[string]hydrationFailure
	// hydrationIssue describes the items the last cacheManifest pass could
	// not put on the screen; empty when everything it tried is cached.
	hydrationIssue string
	now            func() time.Time

	// syncMu serializes pairing, credential refresh and manifest sync.
	syncMu      sync.Mutex
	syncTrigger chan struct{}
	// heartbeatTrigger sends a heartbeat now, so the dashboard sees new
	// content or a command's effect without waiting for the next tick.
	heartbeatTrigger chan struct{}

	authMu                   sync.Mutex
	rejectedCredential       string
	credentialRejections     int
	firstCredentialRejection time.Time
}

func New(cfg config.Config) (*Service, error) {
	if err := os.MkdirAll(cfg.StorageRoot, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.StateRoot, 0o755); err != nil {
		return nil, err
	}

	store, err := state.Open(cfg.StateRoot)
	if err != nil {
		return nil, err
	}
	_ = store.Update(func(next *state.DeviceState) {
		releaseRoot := filepath.Clean(filepath.Join(cfg.StateRoot, "..", "releases"))
		if target, linkErr := os.Readlink(filepath.Join(releaseRoot, "agent", "current")); linkErr == nil {
			next.AgentVersion = filepath.Base(target)
		}
		if target, linkErr := os.Readlink(filepath.Join(releaseRoot, "player", "current")); linkErr == nil {
			next.PlayerVersion = filepath.Base(target)
		}
	})

	return &Service{
		config:            cfg,
		client:            remote.New(cfg.APIBaseURL),
		store:             store,
		start:             time.Now(),
		hydrationFailures: make(map[string]hydrationFailure),
		now:               time.Now,
		syncTrigger:       make(chan struct{}, 1),
		heartbeatTrigger:  make(chan struct{}, 1),
	}, nil
}

func (s *Service) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Service) canAttemptHydration(key string) bool {
	s.hydrationMu.Lock()
	defer s.hydrationMu.Unlock()
	failure, exists := s.hydrationFailures[key]
	return !exists || !s.currentTime().Before(failure.nextAttempt)
}

func (s *Service) recordHydrationFailure(key string, err error) {
	s.hydrationMu.Lock()
	defer s.hydrationMu.Unlock()
	if s.hydrationFailures == nil {
		s.hydrationFailures = make(map[string]hydrationFailure)
	}
	failure := s.hydrationFailures[key]
	failure.attempts++
	delay := transientAssetRetryBaseDelay
	for attempt := 1; attempt < failure.attempts && delay < transientAssetRetryMaxDelay; attempt++ {
		delay *= 2
	}
	if delay > transientAssetRetryMaxDelay {
		delay = transientAssetRetryMaxDelay
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "video is not available") ||
		strings.Contains(message, "private video") ||
		strings.Contains(message, "video has been removed") ||
		strings.Contains(message, "copyright") {
		delay = unavailableAssetRetryDelay
	}
	failure.nextAttempt = s.currentTime().Add(delay)
	failure.message = userFacingError(err)
	s.hydrationFailures[key] = failure
}

// hydrationBackoff reports whether an asset is waiting out a retry delay, and
// why it failed last time.
func (s *Service) hydrationBackoff(key string) (string, bool) {
	s.hydrationMu.Lock()
	defer s.hydrationMu.Unlock()
	failure, exists := s.hydrationFailures[key]
	if !exists || !s.currentTime().Before(failure.nextAttempt) {
		return "", false
	}
	return failure.message, true
}

func (s *Service) setHydrationIssue(issue string) {
	s.hydrationMu.Lock()
	s.hydrationIssue = issue
	s.hydrationMu.Unlock()
}

func (s *Service) currentHydrationIssue() string {
	s.hydrationMu.Lock()
	defer s.hydrationMu.Unlock()
	return s.hydrationIssue
}

func (s *Service) clearHydrationFailure(key string) {
	s.hydrationMu.Lock()
	defer s.hydrationMu.Unlock()
	delete(s.hydrationFailures, key)
}

func (s *Service) Run(ctx context.Context) error {
	_ = s.store.Update(func(next *state.DeviceState) { next.Health.AgentRestarts++ })
	kioskCompatibilityApplied, kioskCompatibilityErr := ensureKioskRuntimeCompatibility()
	if kioskCompatibilityErr != nil {
		log.Printf("kiosk runtime compatibility failed: %v", kioskCompatibilityErr)
	}
	server := local.NewServer(s.config, s.store)
	httpServer := &http.Server{
		Addr:    s.config.ListenAddr,
		Handler: server.Routes(),
	}

	go func() {
		log.Printf("showroom-agent listening on %s", s.config.ListenAddr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("http server error: %v", err)
		}
	}()

	server.OnWiFiOnline(s.requestSync)
	go server.RunWiFiSetup(ctx)
	go s.runSyncLoop(ctx)
	go s.runCommandLoop(ctx)
	go s.runHeartbeatLoop(ctx)
	go s.runScreenshotLoop(ctx)
	go s.runHealthLoop(ctx)
	go s.runWatchdogLoop(ctx)
	_ = systemdnotify.Ready()
	if kioskCompatibilityApplied {
		go func() {
			time.Sleep(time.Second)
			_ = s.runShell(ctx, "systemctl reset-failed showroom-kiosk.service")
			if err := s.runShell(ctx, "systemctl restart showroom-kiosk.service"); err != nil {
				log.Printf("kiosk compatibility restart failed: %v", err)
			}
		}()
	}

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return httpServer.Shutdown(shutdownCtx)
}

func ensureKioskRuntimeCompatibility() (bool, error) {
	const sourcePath = "/usr/local/bin/showroom-start-kiosk"
	const notifyLine = "systemd-notify --ready --pid=\"$$\""
	const compatibilityPath = "/var/lib/showroom/tools/showroom-start-kiosk-compat"
	const dropInDirectory = "/run/systemd/system/showroom-kiosk.service.d"
	const dropInPath = dropInDirectory + "/10-showroom-readiness.conf"

	source, err := os.ReadFile(sourcePath)
	if err != nil {
		return false, nil
	}
	// Images from Aug-Oct 2026 shipped a sync_mpv_playlist that never records
	// what it appended, so each newly saved video is appended again every
	// second and plays over and over. Those scripts have no readiness line, so
	// the broken sync alone is reason enough to run the repaired copy.
	if !strings.Contains(string(source), notifyLine) && !hasBrokenMpvPlaylistSync(string(source)) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(compatibilityPath), 0o755); err != nil {
		return false, err
	}
	compatibility := strings.ReplaceAll(string(source), notifyLine, ": # readiness is managed by systemd Type=simple")
	compatibility = applyKioskPlaylistCompatibility(compatibility)
	execStartOutput, _ := exec.Command("systemctl", "show", "showroom-kiosk.service", "--property=ExecStart", "--value").Output()
	existingCompatibility, _ := os.ReadFile(compatibilityPath)
	restartNeeded := !strings.Contains(string(execStartOutput), compatibilityPath) || string(existingCompatibility) != compatibility
	if err := os.WriteFile(compatibilityPath, []byte(compatibility), 0o755); err != nil {
		return false, err
	}
	if err := os.MkdirAll(dropInDirectory, 0o755); err != nil {
		return false, err
	}
	dropIn := "[Service]\nType=simple\nNotifyAccess=none\nExecStart=\nExecStart=" + compatibilityPath + "\n"
	if err := os.WriteFile(dropInPath, []byte(dropIn), 0o644); err != nil {
		return false, err
	}
	command := exec.Command("systemctl", "daemon-reload")
	if output, err := command.CombinedOutput(); err != nil {
		return false, fmt.Errorf("systemctl daemon-reload: %w: %s", err, strings.TrimSpace(string(output)))
	}
	log.Printf("installed runtime compatibility for legacy kiosk readiness handshake")
	return restartNeeded, nil
}

const brokenMpvSyncImports = "<<'PY'\nimport json\nimport socket\nimport sys\n\ndef read_playlist(path):\n"
const fixedMpvSyncImports = "<<'PY'\nimport json\nimport os\nimport socket\nimport sys\n\ndef read_playlist(path):\n"

// The append loop that took the first line on the socket as the reply. mpv
// broadcasts events on the same socket, so an event could be read instead.
const unmatchedMpvAppendLoop = `    for path in desired[len(loaded):]:
        client.sendall((json.dumps({"command": ["loadfile", path, "append"]}) + "\n").encode("utf-8"))
        response = json.loads(client.recv(65536).decode("utf-8").splitlines()[0])
        if response.get("error") != "success":
            raise SystemExit(3)`
const matchedMpvAppendLoop = `    responses = client.makefile("r", encoding="utf-8")
    # mpv broadcasts events on the same socket, so match replies by request_id.
    for request_id, path in enumerate(desired[len(loaded):], start=1):
        client.sendall((json.dumps({"command": ["loadfile", path, "append"], "request_id": request_id}) + "\n").encode("utf-8"))
        while True:
            response = json.loads(responses.readline())
            if response.get("request_id") == request_id:
                break
        if response.get("error") != "success":
            raise SystemExit(3)`

func hasBrokenMpvPlaylistSync(script string) bool {
	return strings.Contains(script, brokenMpvSyncImports) || strings.Contains(script, unmatchedMpvAppendLoop)
}

func repairMpvPlaylistSync(script string) string {
	script = strings.ReplaceAll(script, brokenMpvSyncImports, fixedMpvSyncImports)
	return strings.ReplaceAll(script, unmatchedMpvAppendLoop, matchedMpvAppendLoop)
}

func applyKioskPlaylistCompatibility(script string) string {
	script = strings.ReplaceAll(script,
		`    "manifestVersion": payload.get("manifestVersion", ""),`+"\n",
		"",
	)
	if !strings.Contains(script, `"positionSeconds": position_seconds`) {
		const legacyPlaybackReporter = `asset_id = sys.argv[1] or None
try:
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
        client.settimeout(1)
        client.connect(sys.argv[3])
        client.sendall(b'{"command":["get_property","path"]}\n')
        response = json.loads(client.recv(65536).decode("utf-8").splitlines()[0])
    with open(sys.argv[4], "r", encoding="utf-8") as handle:
        asset_id = json.load(handle).get(response.get("data"), asset_id)
except (OSError, ValueError, KeyError):
    pass

payload = json.dumps({
    "assetId": asset_id,
    "playlistId": sys.argv[2] or None,
    "state": "playing",
}).encode("utf-8")`
		const progressPlaybackReporter = `asset_id = sys.argv[1] or None
position_seconds = None
try:
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
        client.settimeout(1)
        client.connect(sys.argv[3])
        responses = client.makefile("r", encoding="utf-8")
        client.sendall(b'{"command":["get_property","path"]}\n')
        path_response = json.loads(responses.readline())
        client.sendall(b'{"command":["get_property","time-pos"]}\n')
        position_response = json.loads(responses.readline())
    with open(sys.argv[4], "r", encoding="utf-8") as handle:
        asset_id = json.load(handle).get(path_response.get("data"), asset_id)
    position_seconds = float(position_response.get("data"))
except (OSError, TypeError, ValueError, KeyError):
    raise SystemExit(0)

payload = json.dumps({
    "assetId": asset_id,
    "playlistId": sys.argv[2] or None,
    "state": "playing",
    "positionSeconds": position_seconds,
		}).encode("utf-8")`
		script = strings.Replace(script, legacyPlaybackReporter, progressPlaybackReporter, 1)
	}
	if strings.Contains(script, "trap cleanup EXIT INT TERM") {
		script = strings.Replace(script,
			"trap cleanup EXIT INT TERM",
			"trap cleanup EXIT\ntrap 'exit 0' INT TERM",
			1,
		)
	}
	if !strings.Contains(script, `pkill -TERM -P "${X_PID}"`) {
		script = strings.Replace(script,
			"  if [[ -n \"${X_PID}\" ]]; then\n    kill \"${X_PID}\" 2>/dev/null || true\n",
			"  if [[ -n \"${X_PID}\" ]]; then\n    pkill -TERM -P \"${X_PID}\" 2>/dev/null || true\n    kill \"${X_PID}\" 2>/dev/null || true\n",
			1,
		)
	}
	if !strings.Contains(script, "APP_AUDIO_DEVICE=\"\"") {
		if strings.Contains(script, "APP_TOKEN=\"\"\n") {
			script = strings.Replace(script,
				"APP_TOKEN=\"\"\n",
				"APP_TOKEN=\"\"\nAPP_AUDIO_DEVICE=\"\"\n",
				1,
			)
		} else if strings.Contains(script, "APP_MODE=\"\"\n") {
			script = strings.Replace(script,
				"APP_MODE=\"\"\n",
				"APP_MODE=\"\"\nAPP_AUDIO_DEVICE=\"\"\n",
				1,
			)
		} else {
			script = "APP_AUDIO_DEVICE=\"\"\n" + script
		}
	}
	if !strings.Contains(script, "MPV_LOADED_PLAYLIST=") {
		script = strings.Replace(script,
			"MPV_ASSET_MAP=/tmp/showroom-mpv-assets.json\n",
			"MPV_ASSET_MAP=/tmp/showroom-mpv-assets.json\nMPV_LOADED_PLAYLIST=/tmp/showroom-mpv-loaded.m3u\n",
			1,
		)
	}
	script = strings.Replace(script,
		`    "playlist": playlist_paths,`,
		`    "playlistId": payload.get("playlistId", ""),`,
		1,
	)
	if !strings.Contains(script, `print(int(payload.get("startIndex", 0) or 0))`) {
		script = strings.Replace(script,
			`print(payload.get("playlistId", ""))`,
			"print(payload.get(\"playlistId\", \"\"))\nprint(int(payload.get(\"startIndex\", 0) or 0))",
			1,
		)
	}
	if !strings.Contains(script, "sync_mpv_playlist()") {
		const syncFunction = `sync_mpv_playlist() {
  [[ "${APP_MODE}" == "mpv" && -S "${MPV_SOCKET}" && -f "${MPV_LOADED_PLAYLIST}" ]] || return 0

  python3 - "${MPV_PLAYLIST_PATH:-/tmp/showroom-mpv-playlist.m3u}" "${MPV_LOADED_PLAYLIST}" "${MPV_SOCKET}" <<'PY'
import json
import os
import socket
import sys

def read_playlist(path):
    with open(path, "r", encoding="utf-8") as handle:
        return [line.strip() for line in handle if line.strip() and not line.startswith("#")]

desired = read_playlist(sys.argv[1])
loaded = read_playlist(sys.argv[2])
if desired[:len(loaded)] != loaded:
    raise SystemExit(2)

with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
    client.settimeout(2)
    client.connect(sys.argv[3])
    for path in desired[len(loaded):]:
        client.sendall((json.dumps({"command": ["loadfile", path, "append"]}) + "\n").encode("utf-8"))
        response = json.loads(client.recv(65536).decode("utf-8").splitlines()[0])
        if response.get("error") != "success":
            raise SystemExit(3)

with open(sys.argv[2] + ".next", "w", encoding="utf-8") as handle:
    handle.write("\n".join(desired) + ("\n" if desired else ""))
os.replace(sys.argv[2] + ".next", sys.argv[2])
PY
}

`
		script = strings.Replace(script, "launch_browser() {\n", syncFunction+"launch_browser() {\n", 1)
	}
	if !strings.Contains(script, "detect_mpv_audio_device()") {
		const audioFunction = `detect_mpv_audio_device() {
  if [[ -n "${SHOWROOM_AUDIO_DEVICE:-}" ]]; then
    printf '%s\n' "${SHOWROOM_AUDIO_DEVICE}"
    return
  fi

  local card_path card_index eld_path card_name
  for card_path in /proc/asound/card*; do
    [[ -d "${card_path}" ]] || continue
    card_index="${card_path##*card}"
    for eld_path in "${card_path}"/eld*; do
      [[ -r "${eld_path}" ]] || continue
      grep -q $'^monitor_name[[:space:]]\+[^[:space:]]' "${eld_path}" || continue
      card_name="$(cat "${card_path}/id" 2>/dev/null)"
      [[ -n "${card_name}" ]] || continue
      printf 'alsa/hdmi:CARD=%s,DEV=0\n' "${card_name}"
      return
    done
  done
}

`
		script = strings.Replace(script, "launch_browser() {\n", audioFunction+"launch_browser() {\n", 1)
	}
	if !strings.Contains(script, `audio_device="$(detect_mpv_audio_device)"`) {
		script = strings.Replace(script,
			"  local playlist_path=\"$3\"\n",
			"  local playlist_path=\"$3\"\n  local audio_device\n  audio_device=\"$(detect_mpv_audio_device)\"\n",
			1,
		)
	}
	if !strings.Contains(script, `local start_index="$4"`) {
		script = strings.Replace(script,
			"  local playlist_path=\"$3\"\n",
			"  local playlist_path=\"$3\"\n  local start_index=\"$4\"\n",
			1,
		)
	}
	if !strings.Contains(script, `"--playlist-start=${start_index}"`) {
		script = strings.Replace(script,
			`    "--playlist=${playlist_path}"`,
			"    \"--playlist=${playlist_path}\"\n    \"--playlist-start=${start_index}\"",
			1,
		)
	}
	if !strings.Contains(script, `"--audio-device=${audio_device}"`) {
		script = strings.Replace(script,
			"  rm -f \"${MPV_SOCKET}\"\n",
			"  if [[ -n \"${audio_device}\" ]]; then\n    args+=(\"--audio-device=${audio_device}\")\n    echo \"Routing audio to ${audio_device}\" >&2\n  fi\n\n  rm -f \"${MPV_SOCKET}\"\n",
			1,
		)
	}
	if !strings.Contains(script, "APP_AUDIO_DEVICE=\"${audio_device}\"") {
		script = strings.Replace(script,
			"  APP_MODE=\"mpv\"\n",
			"  APP_MODE=\"mpv\"\n  APP_AUDIO_DEVICE=\"${audio_device}\"\n",
			1,
		)
	}
	if !strings.Contains(script, "MPV_PLAYLIST_PATH=\"${playlist_path}\"") {
		marker := "  APP_AUDIO_DEVICE=\"${audio_device}\"\n"
		if !strings.Contains(script, marker) {
			marker = "  APP_MODE=\"mpv\"\n"
		}
		script = strings.Replace(script,
			marker,
			marker+"  MPV_PLAYLIST_PATH=\"${playlist_path}\"\n  tail -n +2 \"${playlist_path}\" > \"${MPV_LOADED_PLAYLIST}\"\n",
			1,
		)
	}
	const legacySyncCall = `    if ! sync_mpv_playlist; then
      APP_TOKEN=""
    fi`
	const guardedSyncCall = `    if sync_mpv_playlist; then
      :
    else
      sync_status="$?"
      if [[ "${sync_status}" == "2" ]]; then
        APP_TOKEN=""
      fi
    fi`
	script = strings.ReplaceAll(script, legacySyncCall, guardedSyncCall)
	if !strings.Contains(script, `if [[ "${sync_status}" == "2" ]]; then`) {
		const syncCall = `
  if [[ "${DESIRED_MODE}" == "mpv" && "${APP_MODE}" == "mpv" && "${DESIRED_TOKEN}" == "${APP_TOKEN}" && -n "${APP_PID}" ]]; then
` + guardedSyncCall + `
  fi
`
		script = strings.Replace(script,
			"\n  if [[ \"${DESIRED_MODE}\" != \"${APP_MODE}\"",
			syncCall+"\n  if [[ \"${DESIRED_MODE}\" != \"${APP_MODE}\"",
			1,
		)
	}
	if !strings.Contains(script, `START_INDEX="${runtime_lines[9]:-0}"`) {
		script = strings.Replace(script,
			`  CURRENT_PLAYLIST_ID="${runtime_lines[8]:-${CURRENT_MANIFEST_VERSION}}"`,
			"  CURRENT_PLAYLIST_ID=\"${runtime_lines[8]:-${CURRENT_MANIFEST_VERSION}}\"\n  START_INDEX=\"${runtime_lines[9]:-0}\"",
			1,
		)
	}
	if !strings.Contains(script, `"${PLAYLIST_PATH}" "${START_INDEX}"`) {
		script = strings.Replace(script,
			`launch_mpv "${VOLUME}" "${ORIENTATION}" "${PLAYLIST_PATH}"`,
			`launch_mpv "${VOLUME}" "${ORIENTATION}" "${PLAYLIST_PATH}" "${START_INDEX}"`,
			1,
		)
	}
	return repairMpvPlaylistSync(script)
}

func (s *Service) runWatchdogLoop(ctx context.Context) {
	// Keep watchdog liveness independent from network calls, media downloads,
	// screenshot capture, and player recovery. Any of those can legitimately
	// outlive WatchdogSec on a slow connection.
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	_ = systemdnotify.Watchdog()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = systemdnotify.Watchdog()
		}
	}
}

func (s *Service) runHealthLoop(ctx context.Context) {
	interval := s.config.PlayerHealthInterval
	if interval <= 0 {
		interval = 15 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastRecovery time.Time

	collect := func() {
		current := s.store.Snapshot()
		snapshot := health.Collect(ctx, health.Input{
			HardwareProfile:       s.config.HardwareProfile,
			LastPlayerHeartbeatAt: current.LastPlayerHeartbeatAt,
			LastPlayerProgressAt:  current.LastPlayerProgressAt,
			PlayerStaleAfter:      s.config.PlayerStaleAfter,
			AgentRestarts:         current.Health.AgentRestarts,
			PlayerRestarts:        current.Health.PlayerRestarts,
			RollbackCount:         current.Health.RollbackCount,
		})
		if current.LastPlayerHeartbeatAt == "" {
			// systemd owns first-start recovery. Do not create a restart storm
			// while a newly claimed screen is still downloading its first asset.
			snapshot.PlayerHealthy = true
		}
		if !snapshot.PlayerHealthy && current.Credential != "" && time.Since(lastRecovery) > 2*time.Minute {
			if err := s.runShell(ctx, s.config.RestartPlayerCommand); err != nil {
				log.Printf("player health recovery failed: %v", err)
			} else {
				snapshot.PlayerRestarts++
				lastRecovery = time.Now()
			}
		}
		_ = s.store.Update(func(next *state.DeviceState) { next.Health = snapshot })
	}

	collect()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			collect()
		}
	}
}

func (s *Service) runHeartbeatLoop(ctx context.Context) {
	send := func(force bool) {
		snapshot := s.store.Snapshot()
		if err := s.sendHeartbeat(ctx, snapshot, force); err != nil {
			s.noteRequestError(snapshot.Credential, err)
			log.Printf("heartbeat failed: %v", err)
		}
	}
	send(false)

	ticker := time.NewTicker(s.config.HeartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			send(false)
		case <-s.heartbeatTrigger:
			send(true)
		}
	}
}

func (s *Service) requestHeartbeat() {
	if s.heartbeatTrigger == nil {
		return
	}
	select {
	case s.heartbeatTrigger <- struct{}{}:
	default:
	}
}

func (s *Service) runScreenshotLoop(ctx context.Context) {
	ticker := time.NewTicker(s.config.ScreenshotInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			snapshot := s.store.Snapshot()
			if err := s.maybeUploadScreenshot(ctx, snapshot, false); err != nil {
				// Log only: a failed screenshot is not something to draw on
				// the TV, and the dashboard already shows the screenshot's age.
				log.Printf("screenshot upload failed: %v", err)
			}
		}
	}
}

func (s *Service) syncManifest(ctx context.Context, credential string) error {
	manifest, err := s.client.FetchManifest(ctx, credential)
	if err != nil {
		return err
	}

	previousState := s.store.Snapshot()
	previousAssets := previousState.CachedAssets
	cachedAssets, localManifest, err := s.cacheManifest(ctx, manifest)
	if err != nil {
		return err
	}

	if s.store.Snapshot().Credential != credential {
		// The screen was unpaired while media downloaded. Do not resurrect
		// content for an account it no longer belongs to.
		return fmt.Errorf("device credential changed during sync")
	}

	manifestPath := filepath.Join(s.config.StateRoot, "manifest.json")
	previousManifestPath := filepath.Join(s.config.StateRoot, "manifest.previous.json")
	nextPayload, err := json.MarshalIndent(localManifest, "", "  ")
	if err != nil {
		return err
	}
	if existing, readErr := os.ReadFile(manifestPath); readErr != nil || !bytes.Equal(existing, nextPayload) {
		// Only touch the SD card when the playlist actually changed.
		if readErr == nil {
			_ = state.WriteFileAtomic(previousManifestPath, existing, 0o644)
		}
		if err := state.WriteFileAtomic(manifestPath, nextPayload, 0o644); err != nil {
			return err
		}
	}

	if manifest.ManifestVersion != previousState.ManifestVersion {
		// Tell the dashboard the new content landed once state is saved.
		defer s.requestHeartbeat()
	}
	syncIssue := s.currentHydrationIssue()
	if syncIssue != previousState.SyncError {
		// Tell the dashboard about a new problem, or that one cleared.
		defer s.requestHeartbeat()
	}
	// Media from earlier content stays on the card, and on record so it can be
	// reused, until the card needs the space (freeCacheSpace). Switching a
	// screen to another playlist and back must not throw away a playlist that
	// took hours to download.
	earlierAssets := s.retainedEarlierAssets(cachedAssets, previousAssets, previousState.PreviousCachedAssets)
	if err := s.store.Update(func(next *state.DeviceState) {
		next.SyncError = syncIssue
		next.PendingItems = max(0, manifestAssetCount(manifest)-len(cachedAssets))
		next.DeviceID = manifest.DeviceID
		next.ManifestVersion = manifest.ManifestVersion
		next.PreviousManifestVersion = previousState.ManifestVersion
		next.PreviousCachedAssets = earlierAssets
		next.LastSyncAt = nowRFC3339()
		next.LastCloudContactAt = nowRFC3339()
		next.CachedAssets = cachedAssets
	}); err != nil {
		return err
	}

	if savedNewAsset(previousAssets, cachedAssets) && manifestAssetCount(manifest) > len(cachedAssets) {
		// More is waiting and the last download worked: fetch the next item
		// now instead of after the poll interval, so the whole playlist is on
		// the card (and safe from a network drop) as soon as possible. Items
		// that failed are in backoff and do not count, so this cannot spin.
		s.requestSync()
	}
	return nil
}

// retainedEarlierAssets is every saved file from earlier content that is still
// on the card and not part of the current content. Files are only deleted when
// space runs short, so a record is dropped once its file is gone.
func (s *Service) retainedEarlierAssets(current map[string]state.AssetRecord, earlier ...map[string]state.AssetRecord) map[string]state.AssetRecord {
	retained := map[string]state.AssetRecord{}
	for _, records := range earlier {
		for id, record := range records {
			if _, inUse := current[id]; inUse {
				continue
			}
			if _, seen := retained[id]; seen {
				continue
			}
			if !fileExists(filepath.Join(s.config.StorageRoot, record.FileName)) {
				continue
			}
			retained[id] = record
		}
	}
	return retained
}

// savedNewAsset reports whether a sync put a file on the card that the
// previous sync did not have.
func savedNewAsset(previous, current map[string]state.AssetRecord) bool {
	for id, record := range current {
		if before, ok := previous[id]; !ok || before.Checksum != record.Checksum {
			return true
		}
	}
	return false
}

func (s *Service) cacheManifest(ctx context.Context, manifest *remote.DeviceManifest) (map[string]state.AssetRecord, *remote.DeviceManifest, error) {
	stateSnapshot := s.store.Snapshot()
	availableAssets := make(map[string]state.AssetRecord, len(stateSnapshot.CachedAssets)+len(stateSnapshot.PreviousCachedAssets))
	for id, record := range stateSnapshot.PreviousCachedAssets {
		availableAssets[id] = record
	}
	for id, record := range stateSnapshot.CachedAssets {
		availableAssets[id] = record
	}
	cachedAssets := map[string]state.AssetRecord{}

	localManifest := *manifest
	localManifest.DefaultPlaylist = []remote.ManifestPlaylistItem{}
	localManifest.ScheduleWindows = make([]remote.ScheduleWindow, 0, len(manifest.ScheduleWindows))
	manifestPath := filepath.Join(s.config.StateRoot, "manifest.json")
	visiblePlayableAssets := localManifestPlaylistSize(manifestPath)
	progressPublished := visiblePlayableAssets >= initialPlayableAssetTarget
	// Say how much is still to fetch before the first download starts, so a
	// newly paired screen shows "downloading" rather than "nothing assigned".
	pending := 0
	for assetID := range manifestAssetIDs(manifest) {
		record, ok := availableAssets[assetID]
		if !ok || record.Checksum != manifest.AssetChecksums[assetID] || !fileExists(filepath.Join(s.config.StorageRoot, record.FileName)) {
			pending++
		}
	}
	if pending != stateSnapshot.PendingItems {
		_ = s.store.Update(func(next *state.DeviceState) { next.PendingItems = pending })
	}
	publishProgress := func() error {
		if progressPublished || manifestPlaylistSize(&localManifest) < initialPlayableAssetTarget {
			return nil
		}
		if s.store.Snapshot().Credential != stateSnapshot.Credential {
			// Never write content for an account the screen left mid-sync.
			return fmt.Errorf("device credential changed during sync")
		}
		if err := writeJSONFile(manifestPath, &localManifest); err != nil {
			return err
		}
		if err := s.store.Update(func(next *state.DeviceState) {
			next.DeviceID = manifest.DeviceID
			next.ManifestVersion = manifest.ManifestVersion
			next.LastSyncAt = time.Now().UTC().Format(time.RFC3339)
			next.CachedAssets = cloneAssetRecords(cachedAssets)
			next.PendingItems = max(0, manifestAssetCount(manifest)-len(cachedAssets))
			next.LastError = ""
		}); err != nil {
			return err
		}
		progressPublished = true
		log.Printf("activated %d verified assets while the remaining playlist hydrates", manifestPlaylistSize(&localManifest))
		return nil
	}

	// failed maps each asset that is not on the screen to the reason, for the
	// dashboard. Assets merely waiting for their turn to download are not in it.
	failed := map[string]string{}
	firstFailure := ""
	noteFailed := func(assetID string, reason string) {
		if _, seen := failed[assetID]; !seen {
			failed[assetID] = reason
		}
		if firstFailure == "" {
			firstFailure = reason
		}
	}
	s.setHydrationIssue("")
	cacheFreed := false

	newDownloads := 0
	downloadLimit := manifestHydrationDownloadLimit(len(availableAssets))
	rewrite := func(item remote.ManifestPlaylistItem) (remote.ManifestPlaylistItem, bool, error) {
		fileName := remote.AssetFileName(item)
		destPath := filepath.Join(s.config.StorageRoot, fileName)
		expectedChecksum := manifest.AssetChecksums[item.AssetID]
		hydrationKey := item.AssetID + ":" + expectedChecksum
		existing, ok := availableAssets[item.AssetID]
		cached := ok && existing.Checksum == expectedChecksum && fileExists(filepath.Join(s.config.StorageRoot, existing.FileName))
		if !cached {
			if reason, waiting := s.hydrationBackoff(hydrationKey); waiting {
				noteFailed(item.AssetID, reason)
				return item, false, nil
			}
			if newDownloads >= downloadLimit {
				return item, false, nil
			}
			if err := s.ensureCacheBudget(); err != nil {
				if !cacheFreed {
					// Drop files neither the playing nor the incoming content
					// uses before giving up on this item.
					cacheFreed = true
					s.freeCacheSpace(manifest, cachedAssets)
					err = s.ensureCacheBudget()
				}
				if err != nil {
					return item, false, err
				}
			}
			var err error
			if item.SourceType == "youtube" || remote.IsYouTubeURL(item.URL) {
				err = s.downloadYouTubeVideo(ctx, item.URL, destPath)
			} else {
				err = s.client.DownloadFile(ctx, item.URL, destPath)
			}
			if err != nil {
				s.recordHydrationFailure(hydrationKey, err)
				return item, false, err
			}
			newDownloads++
		} else {
			fileName = existing.FileName
			destPath = filepath.Join(s.config.StorageRoot, fileName)
		}

		if err := validateCachedAsset(destPath, expectedChecksum); err != nil {
			s.recordHydrationFailure(hydrationKey, err)
			return item, false, fmt.Errorf("validate cached asset %s: %w", item.AssetID, err)
		}
		s.clearHydrationFailure(hydrationKey)
		cachedAssets[item.AssetID] = state.AssetRecord{
			FileName: fileName,
			Checksum: expectedChecksum,
		}

		item.URL = "/assets/" + fileName
		if item.AssetType == "video" && item.DurationSeconds <= 0 {
			duration, err := probeMediaDuration(ctx, destPath)
			if err != nil {
				return item, false, fmt.Errorf("probe video %s: %w", item.AssetID, err)
			}
			item.DurationSeconds = duration
		}
		return item, true, nil
	}

	failures := 0
	for _, item := range manifest.DefaultPlaylist {
		nextItem, ready, err := rewrite(item)
		if err != nil {
			failures++
			noteFailed(item.AssetID, userFacingError(err))
			log.Printf("media asset %s was skipped during hydration: %v", item.AssetID, err)
			continue
		}
		if !ready {
			continue
		}
		localManifest.DefaultPlaylist = append(localManifest.DefaultPlaylist, nextItem)
		if err := publishProgress(); err != nil {
			return nil, nil, err
		}
	}

	for _, window := range manifest.ScheduleWindows {
		nextWindow := window
		nextWindow.Playlist = clonePlaylist(window.Playlist)
		nextWindow.Playlist = []remote.ManifestPlaylistItem{}
		for _, item := range window.Playlist {
			nextItem, ready, err := rewrite(item)
			if err != nil {
				failures++
				noteFailed(item.AssetID, userFacingError(err))
				log.Printf("scheduled media asset %s was skipped during hydration: %v", item.AssetID, err)
				continue
			}
			if !ready {
				continue
			}
			nextWindow.Playlist = append(nextWindow.Playlist, nextItem)
			if err := publishProgress(); err != nil {
				return nil, nil, err
			}
		}
		if len(nextWindow.Playlist) > 0 {
			localManifest.ScheduleWindows = append(localManifest.ScheduleWindows, nextWindow)
		}
	}

	if len(failed) > 0 {
		s.setHydrationIssue(fmt.Sprintf("%d of %d items are not on the screen yet: %s", len(failed), manifestAssetCount(manifest), firstFailure))
	}
	if manifestPlaylistSize(&localManifest) == 0 {
		if manifestPlaylistSize(manifest) == 0 {
			// Nothing is assigned to this screen. That is a valid state, not a
			// failure: clear what was playing instead of showing removed content
			// forever.
			return cachedAssets, &localManifest, nil
		}
		if issue := s.currentHydrationIssue(); issue != "" {
			return nil, nil, errors.New(issue)
		}
		return nil, nil, fmt.Errorf("no playable media assets were available after %d hydration failures", failures)
	}
	if failures > 0 {
		log.Printf("manifest hydration retained playback after skipping %d unavailable assets", failures)
	}
	return cachedAssets, &localManifest, nil
}

func manifestHydrationDownloadLimit(cachedAssetCount int) int {
	if cachedAssetCount < initialPlayableAssetTarget {
		return initialPlayableAssetTarget - cachedAssetCount
	}
	return hydrationBatchSize
}

// manifestAssetCount is the number of distinct assets a manifest plays.
func manifestAssetCount(manifest *remote.DeviceManifest) int {
	ids := manifestAssetIDs(manifest)
	return len(ids)
}

func manifestAssetIDs(manifest *remote.DeviceManifest) map[string]struct{} {
	ids := map[string]struct{}{}
	if manifest == nil {
		return ids
	}
	for _, item := range manifest.DefaultPlaylist {
		ids[item.AssetID] = struct{}{}
	}
	for _, window := range manifest.ScheduleWindows {
		for _, item := range window.Playlist {
			ids[item.AssetID] = struct{}{}
		}
	}
	return ids
}

func manifestPlaylistSize(manifest *remote.DeviceManifest) int {
	if manifest == nil {
		return 0
	}
	total := len(manifest.DefaultPlaylist)
	for _, window := range manifest.ScheduleWindows {
		total += len(window.Playlist)
	}
	return total
}

func localManifestPlaylistSize(path string) int {
	payload, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var manifest remote.DeviceManifest
	if err := json.Unmarshal(payload, &manifest); err != nil {
		return 0
	}
	return manifestPlaylistSize(&manifest)
}

func (s *Service) ensureCacheBudget() error {
	freeBytes, _ := diskUsage(s.config.StorageRoot)
	if s.config.CacheMinFreeBytes > 0 && freeBytes < s.config.CacheMinFreeBytes {
		return fmt.Errorf("Screen storage is full (%s free). Remove items from this screen's playlists.", formatBytes(freeBytes))
	}
	if s.config.CacheMaxBytes <= 0 {
		return nil
	}
	var used int64
	_ = filepath.WalkDir(s.config.StorageRoot, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if info, infoErr := entry.Info(); infoErr == nil {
			used += info.Size()
		}
		return nil
	})
	if used >= s.config.CacheMaxBytes {
		return fmt.Errorf("This screen's media limit (%s) is reached. Remove items from its playlists.", formatBytes(s.config.CacheMaxBytes))
	}
	return nil
}

func formatBytes(value int64) string {
	const gigabyte = 1 << 30
	if value >= gigabyte {
		return fmt.Sprintf("%.1f GB", float64(value)/gigabyte)
	}
	return fmt.Sprintf("%d MB", value>>20)
}

// freeCacheSpace deletes cached files that neither the content on screen nor
// the incoming manifest uses: media from an older playlist kept for reuse, and
// leftovers of downloads for items that were since removed. This is the only
// place saved media from earlier content is deleted: it is kept for reuse
// until a new download needs the room.
func (s *Service) freeCacheSpace(manifest *remote.DeviceManifest, admitted map[string]state.AssetRecord) {
	keepIDs := manifestAssetIDs(manifest)
	keepFiles := map[string]struct{}{}
	for id, record := range s.store.Snapshot().CachedAssets {
		keepIDs[id] = struct{}{}
		keepFiles[record.FileName] = struct{}{}
	}
	for id, record := range admitted {
		keepIDs[id] = struct{}{}
		keepFiles[record.FileName] = struct{}{}
	}
	entries, err := os.ReadDir(s.config.StorageRoot)
	if err != nil {
		return
	}
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || strings.HasPrefix(name, ".") {
			continue
		}
		if _, keep := keepFiles[name]; keep {
			continue
		}
		// Cached media is named <asset id>.<extension>, with ".part" or a
		// yt-dlp format suffix while it downloads.
		assetID, _, _ := strings.Cut(name, ".")
		if _, keep := keepIDs[assetID]; keep {
			continue
		}
		if err := os.Remove(filepath.Join(s.config.StorageRoot, name)); err == nil {
			removed++
		}
	}
	if removed > 0 {
		log.Printf("freed media storage by removing %d files no playlist on this screen uses", removed)
	}
}

func (s *Service) downloadYouTubeVideo(ctx context.Context, sourceURL string, destPath string) error {
	if strings.TrimSpace(sourceURL) == "" {
		return fmt.Errorf("youtube source url is required")
	}

	youTubeDLBinary, err := s.resolveYouTubeDLBinary(ctx)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}

	destBase := strings.TrimSuffix(destPath, filepath.Ext(destPath))
	outputTemplate := destBase + ".%(ext)s"
	downloadTimeout := s.config.YouTubeDownloadTimeout
	if downloadTimeout <= 0 {
		downloadTimeout = 15 * time.Minute
	}
	downloadCtx, cancel := context.WithTimeout(ctx, downloadTimeout)
	cmd := exec.CommandContext(
		downloadCtx,
		youTubeDLBinary,
		"--no-cache-dir",
		"--no-progress",
		"--no-part",
		"--no-playlist",
		"--force-overwrites",
		"--socket-timeout",
		"15",
		"--retries",
		"3",
		"--fragment-retries",
		"3",
		"--file-access-retries",
		"3",
		"--extractor-retries",
		"3",
		"--format",
		s.config.YouTubeFormat,
		"--merge-output-format",
		"mp4",
		"--remux-video",
		"mp4",
		"--output",
		outputTemplate,
		sourceURL,
	)
	toolCacheRoot := filepath.Join(s.config.StorageRoot, ".tool-cache")
	cmd.Env = append(os.Environ(),
		"HOME="+toolCacheRoot,
		"XDG_CACHE_HOME="+toolCacheRoot,
		"PYTHONPYCACHEPREFIX="+filepath.Join(toolCacheRoot, "python"),
	)
	defer cancel()

	output, err := cmd.CombinedOutput()
	if err != nil {
		if downloadCtx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("yt-dlp download timed out after %s: %s", downloadTimeout, strings.TrimSpace(string(output)))
		}
		return fmt.Errorf("yt-dlp download failed: %s", strings.TrimSpace(string(output)))
	}

	matches, err := filepath.Glob(destBase + ".*")
	if err != nil {
		return err
	}

	for _, match := range matches {
		if match == destPath {
			return nil
		}
	}

	for _, match := range matches {
		if filepath.Ext(match) != ".mp4" {
			continue
		}
		if err := os.Rename(match, destPath); err != nil {
			return err
		}
		return nil
	}

	return fmt.Errorf("yt-dlp completed without producing %s", filepath.Base(destPath))
}

func (s *Service) resolveYouTubeDLBinary(ctx context.Context) (string, error) {
	version := strings.TrimSpace(s.config.YouTubeDLManagedVersion)
	url := strings.TrimSpace(s.config.YouTubeDLManagedURL)
	checksum := normalizeSHA256(s.config.YouTubeDLManagedSHA256)
	if version == "" || url == "" || checksum == "" {
		binary, err := exec.LookPath(s.config.YouTubeDLBinary)
		if err != nil {
			return "", fmt.Errorf("yt-dlp binary %q not found in PATH", s.config.YouTubeDLBinary)
		}
		return binary, nil
	}

	toolsRoot := filepath.Clean(filepath.Join(s.config.StateRoot, "..", "tools"))
	binaryPath := filepath.Join(toolsRoot, "yt-dlp-"+version)
	if verifySHA256(binaryPath, checksum) == nil {
		if err := os.Chmod(binaryPath, 0o755); err != nil {
			return "", err
		}
		return binaryPath, nil
	}

	if err := os.MkdirAll(toolsRoot, 0o755); err != nil {
		return "", err
	}
	tempPath := binaryPath + ".download"
	_ = os.Remove(tempPath)
	if err := s.client.DownloadFile(ctx, url, tempPath); err != nil {
		return "", fmt.Errorf("download managed yt-dlp %s: %w", version, err)
	}
	defer os.Remove(tempPath)
	if err := verifySHA256(tempPath, checksum); err != nil {
		return "", fmt.Errorf("verify managed yt-dlp %s: %w", version, err)
	}
	if err := os.Chmod(tempPath, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tempPath, binaryPath); err != nil {
		return "", err
	}
	return binaryPath, nil
}

func (s *Service) processCommands(ctx context.Context, credential string, wait time.Duration) (int, error) {
	batch, err := s.client.FetchCommands(ctx, credential, wait)
	if err != nil {
		return 0, err
	}
	if contentChanged(batch.ManifestVersion, s.store.Snapshot().ManifestVersion) {
		// New content was published from the dashboard; fetch it now rather
		// than on the next regular sync.
		s.requestSync()
	}
	commands := batch.Commands
	if len(commands) > 0 {
		// Report back once this batch is done, so the dashboard reflects a
		// blank, restart or sync within seconds.
		defer s.requestHeartbeat()
	}

	for _, command := range commands {
		command := command
		if err := s.executeCommand(ctx, credential, command); err != nil {
			s.noteRequestError(credential, err)
			log.Printf("command %s failed: %v", command.CommandType, err)
		}
	}

	return len(commands), nil
}

func (s *Service) executeCommand(ctx context.Context, credential string, command remote.DeviceCommand) error {
	if completed, ok := s.store.Snapshot().CompletedCommands[command.ID]; ok {
		return s.client.PostCommandResult(ctx, credential, map[string]interface{}{
			"commandId": command.ID, "status": completed.Status, "message": completed.Message,
			"completedAt": completed.CompletedAt, "leaseToken": command.LeaseToken,
		})
	}
	if command.CommandType == "reboot_device" {
		// Report success before rebooting: the reboot kills this process, and
		// an unreported command would be redelivered after boot and reboot the
		// screen again. The stored result answers any redelivery instead.
		if err := s.finishCommand(ctx, credential, command, nil); err != nil {
			log.Printf("reboot result could not be reported yet: %v", err)
		}
		return s.runShell(ctx, s.config.RebootCommand)
	}

	var err error
	switch command.CommandType {
	case "sync_now":
		err = s.syncNow(ctx, credential)
	case "take_screenshot":
		err = s.maybeUploadScreenshot(ctx, s.store.Snapshot(), true)
	case "restart_player":
		err = s.runShell(ctx, s.config.RestartPlayerCommand)
	case "blank_screen":
		err = s.runShell(ctx, s.config.BlankScreenCommand)
	case "unblank_screen":
		err = s.runShell(ctx, s.config.UnblankScreenCommand)
	case "update_release":
		err = s.applyReleaseUpdate(ctx, command.ID, command.Payload)
	case "update_network":
		ssid, _ := command.Payload["ssid"].(string)
		password, _ := command.Payload["password"].(string)
		priority := 100
		if rawPriority, ok := command.Payload["priority"].(float64); ok {
			priority = int(rawPriority)
		}
		if strings.TrimSpace(ssid) == "" || password == "" {
			err = fmt.Errorf("update_network requires ssid and password")
		} else {
			err = local.ConfigureWiFi(ctx, ssid, password, priority)
		}
	default:
		err = fmt.Errorf("unsupported command: %s", command.CommandType)
	}

	if finishErr := s.finishCommand(ctx, credential, command, err); finishErr != nil {
		return finishErr
	}
	return err
}

// syncNow handles the dashboard's "Sync now" button by waking the sync loop.
// It does not run the sync inline: a sync can spend minutes downloading
// media, and the command loop must stay free for the next button press. The
// dashboard follows the sync through the screen's reported content state.
func (s *Service) syncNow(ctx context.Context, credential string) error {
	s.requestSync()
	return nil
}

// contentChanged reports whether the server published content the screen has
// not synced yet. An empty server version means the server did not say.
func contentChanged(published string, local string) bool {
	return published != "" && published != local
}

// finishCommand persists a command's outcome locally, then reports it. The
// local record lets a redelivered command be answered without running twice.
func (s *Service) finishCommand(ctx context.Context, credential string, command remote.DeviceCommand, err error) error {
	payload := map[string]interface{}{
		"commandId": command.ID,
		"status":    "succeeded",
	}
	if command.LeaseToken != "" {
		payload["leaseToken"] = command.LeaseToken
	}
	if err != nil {
		payload["status"] = "failed"
		payload["message"] = err.Error()
	}
	payload["completedAt"] = time.Now().UTC().Format(time.RFC3339)
	completed := state.CompletedCommand{Status: payload["status"].(string), CompletedAt: payload["completedAt"].(string)}
	if message, ok := payload["message"].(string); ok {
		completed.Message = message
	}
	if storeErr := s.store.Update(func(next *state.DeviceState) {
		next.CompletedCommands[command.ID] = completed
		if len(next.CompletedCommands) > 500 {
			for id := range next.CompletedCommands {
				if id != command.ID {
					delete(next.CompletedCommands, id)
					break
				}
			}
		}
	}); storeErr != nil {
		return storeErr
	}

	if postErr := s.client.PostCommandResult(ctx, credential, payload); postErr != nil {
		return fmt.Errorf("command result post failed: %w", postErr)
	}
	return nil
}

func (s *Service) maybeSendHeartbeat(ctx context.Context, current state.DeviceState) error {
	return s.sendHeartbeat(ctx, current, false)
}

// minForcedHeartbeatSpacing keeps a burst of triggered heartbeats (several
// commands in a row) from flooding the control plane.
const minForcedHeartbeatSpacing = 2 * time.Second

func (s *Service) sendHeartbeat(ctx context.Context, current state.DeviceState, force bool) error {
	if current.Credential == "" || current.DeviceID == "" {
		return nil
	}

	minSpacing := s.config.HeartbeatInterval / 2
	if force {
		minSpacing = minForcedHeartbeatSpacing
	}
	if current.LastHeartbeatAt != "" {
		lastHeartbeatAt, err := time.Parse(time.RFC3339, current.LastHeartbeatAt)
		// Only skip a heartbeat that was just sent (for example right after
		// claiming). Skipping anything under a full interval would halve the
		// heartbeat rate, because ticks land slightly before the interval ends.
		// A timestamp in the future means the clock was set back (a Pi has no
		// battery clock). Send anyway, or the screen would look offline until
		// the clock caught up.
		if elapsed := time.Since(lastHeartbeatAt); err == nil && elapsed >= 0 && elapsed < minSpacing {
			return nil
		}
	}

	freeBytes, totalBytes := diskUsage(s.config.StorageRoot)
	agentVersion := current.AgentVersion
	if agentVersion == "" {
		agentVersion = "agent-v1"
	}
	playerVersion := current.PlayerVersion
	if playerVersion == "" {
		playerVersion = "player-v1"
	}
	syncError := current.LastError
	if syncError == "" {
		syncError = current.SyncError
	}
	payload := map[string]interface{}{
		"deviceId":          current.DeviceID,
		"manifestVersion":   current.ManifestVersion,
		"appVersion":        playerVersion,
		"agentVersion":      agentVersion,
		"uptimeSeconds":     int(time.Since(s.start).Seconds()),
		"storageFreeBytes":  freeBytes,
		"storageTotalBytes": totalBytes,
		"currentAssetId":    current.CurrentAssetID,
		"currentPlaylistId": current.CurrentPlaylistID,
		"lastSeenAt":        time.Now().UTC().Format(time.RFC3339),
		"appliance":         applianceDescriptor(strings.TrimSpace(s.config.SystemUpdateCommand) != ""),
		"health":            current.Health,
		// Older control planes drop this field; newer ones show it on the
		// dashboard so a stuck download or a bad file is visible remotely.
		"sync": map[string]interface{}{
			"lastSyncAt": current.LastSyncAt,
			"lastError":  redactURLQueries(syncError),
			// How much of the assigned content is saved on the card, so the
			// dashboard can say whether the screen would play without internet.
			"savedItems": len(current.CachedAssets),
			"totalItems": len(current.CachedAssets) + current.PendingItems,
			// This agent follows repeating (time of day) schedules.
			"repeatingSchedules": true,
		},
	}

	if err := s.client.PostHeartbeat(ctx, current.Credential, payload); err != nil {
		return err
	}

	return s.store.Update(func(next *state.DeviceState) {
		next.LastHeartbeatAt = nowRFC3339()
		next.LastCloudContactAt = nowRFC3339()
	})
}

func (s *Service) maybeUploadScreenshot(ctx context.Context, current state.DeviceState, force bool) error {
	if current.Credential == "" || current.DeviceID == "" {
		return nil
	}

	if !force && current.LastScreenshotAt != "" {
		lastScreenshotAt, err := time.Parse(time.RFC3339, current.LastScreenshotAt)
		if elapsed := time.Since(lastScreenshotAt); err == nil && elapsed >= 0 && elapsed < s.config.ScreenshotInterval {
			return nil
		}
	}

	if err := s.captureScreenshot(ctx); err != nil {
		return err
	}

	capturedAt := time.Now().UTC().Format(time.RFC3339)
	if err := s.client.UploadScreenshot(ctx, current.Credential, current.DeviceID, capturedAt, screenshotPath); err != nil {
		return err
	}

	return s.store.Update(func(next *state.DeviceState) {
		next.LastScreenshotAt = capturedAt
	})
}

func (s *Service) captureScreenshot(ctx context.Context) error {
	return s.runShell(ctx, s.config.ScreenshotCommand)
}

func (s *Service) runShell(ctx context.Context, command string) error {
	if strings.TrimSpace(command) == "" {
		return nil
	}

	cmd := exec.CommandContext(ctx, "sh", "-lc", command)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s: %s", command, strings.TrimSpace(string(output)))
	}
	return nil
}

func (s *Service) recordError(err error) {
	if err == nil {
		return
	}

	message := userFacingError(err)
	_ = s.store.Update(func(next *state.DeviceState) {
		next.LastError = message
	})
}

// userFacingError turns a failure into text for the screen and the dashboard.
// Both show it to people who cannot read a Go error.
func userFacingError(err error) string {
	if message := connectivityMessage(err); message != "" {
		return message
	}
	// Signed media URLs must not end up on the screen or in the dashboard.
	message := redactURLQueries(strings.TrimSpace(err.Error()))
	lower := strings.ToLower(message)
	if strings.Contains(lower, "yt-dlp") || strings.Contains(lower, "youtube") {
		return "YouTube content could not be prepared. The player will retry automatically."
	}
	const maxLength = 240
	if len(message) > maxLength {
		return strings.TrimSpace(message[:maxLength-1]) + "…"
	}
	return message
}

// connectivityMessage explains a network-level failure in plain words, or
// returns "" when err is something else.
func connectivityMessage(err error) string {
	var httpErr *remote.HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.StatusCode >= 500 || httpErr.StatusCode == http.StatusTooManyRequests {
			return "Digital Curator is not answering right now. The screen will keep trying."
		}
		return ""
	}
	var certErr x509.CertificateInvalidError
	if errors.As(err, &certErr) && certErr.Reason == x509.Expired {
		return "Secure connection failed. The screen's clock may be wrong; it sets itself once it is online. The screen will keep trying."
	}
	var urlErr *url.Error
	var netErr net.Error
	if errors.As(err, &urlErr) || errors.As(err, &netErr) {
		return "No internet connection. Check the network; the screen will keep trying."
	}
	return ""
}

var urlQueryPattern = regexp.MustCompile(`(https?://[^\s?#"']+)[?#](?:[^\s"']*[^\s"':,.;)])?`)

// redactURLQueries drops query strings from URLs in an error before it leaves
// the screen: media URLs can carry signed access tokens.
func redactURLQueries(message string) string {
	return urlQueryPattern.ReplaceAllString(message, "$1")
}

func clonePlaylist(items []remote.ManifestPlaylistItem) []remote.ManifestPlaylistItem {
	copyItems := make([]remote.ManifestPlaylistItem, len(items))
	copy(copyItems, items)
	return copyItems
}

func cloneAssetRecords(records map[string]state.AssetRecord) map[string]state.AssetRecord {
	copyRecords := make(map[string]state.AssetRecord, len(records))
	for assetID, record := range records {
		copyRecords[assetID] = record
	}
	return copyRecords
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func validateCachedAsset(path string, expectedChecksum string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() || info.Size() == 0 {
		return fmt.Errorf("cached file is empty or invalid")
	}

	normalized := normalizeSHA256(expectedChecksum)
	if len(normalized) == 64 {
		if err := verifySHA256(path, normalized); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) pruneCachedAssets(previous, active map[string]state.AssetRecord) {
	activeFiles := make(map[string]struct{}, len(active))
	for _, record := range active {
		activeFiles[record.FileName] = struct{}{}
	}

	for _, record := range previous {
		if _, keep := activeFiles[record.FileName]; keep {
			continue
		}
		path := filepath.Join(s.config.StorageRoot, record.FileName)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("unable to prune stale cached asset %s: %v", record.FileName, err)
		}
	}
}

func probeMediaDuration(ctx context.Context, path string) (int, error) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return 0, err
	}

	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		probeCtx,
		"ffprobe",
		"-v",
		"error",
		"-show_entries",
		"format=duration",
		"-of",
		"default=noprint_wrappers=1:nokey=1",
		path,
	)

	output, err := cmd.Output()
	if err != nil {
		return 0, err
	}

	value := strings.TrimSpace(string(output))
	if value == "" {
		return 0, fmt.Errorf("ffprobe returned empty duration")
	}

	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, err
	}
	if seconds <= 0 {
		return 0, fmt.Errorf("invalid duration %q", value)
	}

	return int(seconds + 0.5), nil
}

func credentialNeedsRefresh(raw string) (time.Time, bool) {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}, true
	}

	expiresAt, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, true
	}

	return expiresAt, time.Until(expiresAt) <= credentialRefreshWindow
}

func expiresAtRFC3339(expiresInSeconds int) string {
	if expiresInSeconds <= 0 {
		return ""
	}

	return time.Now().UTC().Add(time.Duration(expiresInSeconds) * time.Second).Format(time.RFC3339)
}

func writeJSONFile(path string, value interface{}) error {
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return state.WriteFileAtomic(path, payload, 0o644)
}

func diskUsage(path string) (freeBytes int64, totalBytes int64) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0
	}

	freeBytes = int64(stat.Bavail) * int64(stat.Bsize)
	totalBytes = int64(stat.Blocks) * int64(stat.Bsize)
	return freeBytes, totalBytes
}
