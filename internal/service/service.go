package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	ipc "github.com/librescoot/redis-ipc"
	"github.com/librescoot/ums-service/pkg/config"
	"github.com/librescoot/ums-service/pkg/dbc"
	"github.com/librescoot/ums-service/pkg/diagnostics"
	"github.com/librescoot/ums-service/pkg/disk"
	"github.com/librescoot/ums-service/pkg/logbundles"
	"github.com/librescoot/ums-service/pkg/maps"
	"github.com/librescoot/ums-service/pkg/onboot"
	"github.com/librescoot/ums-service/pkg/radiogaga"
	"github.com/librescoot/ums-service/pkg/scripts"
	"github.com/librescoot/ums-service/pkg/settings"
	"github.com/librescoot/ums-service/pkg/umslog"
	"github.com/librescoot/ums-service/pkg/update"
	"github.com/librescoot/ums-service/pkg/uplink"
	"github.com/librescoot/ums-service/pkg/usb"
	"github.com/librescoot/ums-service/pkg/wireguard"
)

const logBundleKeepCount = 10

const (
	// installAwaitTimeout is the per-window liveness timeout for the
	// install awaiter. The window resets whenever an install is
	// genuinely still progressing (see update.WaitForCompletion), so a
	// slow install is not abandoned mid-flight; only a window that
	// expires with no install activity ends the wait early.
	installAwaitTimeout = 10 * time.Minute
	// installOverallCap bounds the total time the awaiter keeps the
	// MDB reboot-ownership claim while waiting. It must be generous
	// enough to cover slow delta installs (observed ~12 min on the bench
	// for 063513) with large margin.
	installOverallCap  = 2 * time.Hour
	mdbRebootOwnerPath = "/run/librescoot/ums-mdb-reboot-owner"
)

var rebootAllowedVehicleStates = map[string]bool{
	"stand-by":      true,
	"parked":        true,
	"shutting-down": true,
}

// operation is a single mode transition. A stable state is represented by an
// operation whose done channel is already closed.
type operation struct {
	target string
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

type hashPublisher interface {
	Set(string, any, ...ipc.SetOption) error
	SetMany(map[string]any, ...ipc.SetOption) error
}

type Service struct {
	config        *config.Config
	client        *ipc.Client
	watcher       *ipc.HashWatcher
	publisher     hashPublisher
	usbCtrl       *usb.Controller
	diskMgr       *disk.Manager
	dbcInterface  *dbc.Interface
	settingsLdr   *settings.Loader
	updateLdr     *update.Loader
	mapsUpdater   *maps.Updater
	wgManager     *wireguard.Manager
	diagnostics   *diagnostics.Collector
	scriptRunner  *scripts.Runner
	logBundlesMgr *logbundles.Manager
	radioGagaMgr  *radiogaga.Manager
	uplinkMgr     *uplink.Manager
	onbootMgr     *onboot.Manager
	dispatchMu    sync.Mutex // serializes mode requests through teardown
	mu            sync.Mutex // protects currentOp, detach state, and reboot state
	currentOp     *operation
	detachCount   int
	// umsModeType is the achieved UMS state: it is set only after a successful
	// UMS attach and cleared immediately after a successful switch back.
	umsModeType   string
	serviceCtx    context.Context    // set in Run; parent for operation and reboot goroutines
	rebootWatcher context.CancelFunc // cancel pending reboot goroutine; nil if none
	rebootGen     int                // increments per startRebootWatcher; lets a stale goroutine know it's been superseded
	rebootClaim   rebootClaim
}

// rebootClaim tracks who must settle the MDB reboot-owner claim. While the
// claim is held update-service leaves its pending MDB install alone, and once
// it is cleared retries only at the next stand-by entry, so a claim nobody
// settles leaves the MDB pending-reboot.
type rebootClaim int

const (
	claimNone rebootClaim = iota
	// claimAwaiter: a live awaiter holds the claim and settles it on exit.
	claimAwaiter
	// claimOrphaned: the awaiter was superseded by a UMS re-entry. The claim
	// stays held through that session; the next awaiter inherits it, or the
	// operation that ends the session without one settles it.
	claimOrphaned
)

func New(cfg *config.Config) (*Service, error) {
	redisHost, redisPort, err := parseRedisAddr(cfg.RedisAddr)
	if err != nil {
		return nil, fmt.Errorf("invalid REDIS_ADDR %q: %w", cfg.RedisAddr, err)
	}

	client, err := ipc.New(
		ipc.WithAddress(redisHost),
		ipc.WithPort(redisPort),
		ipc.WithCodec(ipc.StringCodec{}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Redis client: %w", err)
	}

	usbCtrl := usb.NewController(cfg.USBDriveFile)
	diskMgr := disk.NewManager(cfg.USBDriveFile, cfg.USBDriveSize)

	dbcInterface := dbc.New("/data/dbc", client)
	settingsLdr := settings.New()
	mapsUpdater := maps.New(dbcInterface, client)
	wgManager := wireguard.New()

	updateLdr := update.New(client, dbcInterface)
	scriptRunner := scripts.New(dbcInterface)

	svc := &Service{
		config:        cfg,
		client:        client,
		watcher:       client.NewHashWatcher("usb"),
		publisher:     client.NewHashPublisher("usb"),
		usbCtrl:       usbCtrl,
		diskMgr:       diskMgr,
		dbcInterface:  dbcInterface,
		settingsLdr:   settingsLdr,
		updateLdr:     updateLdr,
		mapsUpdater:   mapsUpdater,
		wgManager:     wgManager,
		diagnostics:   diagnostics.New(client),
		scriptRunner:  scriptRunner,
		logBundlesMgr: logbundles.New(),
		radioGagaMgr:  radiogaga.New(),
		uplinkMgr:     uplink.New(),
		onbootMgr:     onboot.New(),
	}

	svc.watcher.OnField("mode", svc.handleModeChange)

	return svc, nil
}

func parseRedisAddr(addr string) (string, int, error) {
	const defaultPort = 6379

	host, portStr, err := net.SplitHostPort(addr)
	if err == nil {
		port, convErr := strconv.Atoi(portStr)
		if convErr != nil {
			return "", 0, fmt.Errorf("invalid port %q", portStr)
		}
		return host, port, nil
	}

	if strings.Contains(err.Error(), "missing port in address") {
		return addr, defaultPort, nil
	}

	return "", 0, err
}

func (s *Service) Run(ctx context.Context) error {
	log.Println("Starting UMS service...")
	s.serviceCtx = ctx

	if err := s.diskMgr.Initialize(); err != nil {
		return fmt.Errorf("failed to initialize disk manager: %w", err)
	}

	s.runStartupCleanup()
	// Reconcile the MDB reboot-owner claim with what actually happened
	// before this process started. Invariant: the claim is held by a
	// live awaiter; a restarted ums-service adopts an install that
	// already completed (MDB at pending-reboot) when no other component
	// is mid-flight, because update-service defers to the claim and
	// would otherwise wait forever for a reboot nobody owns. Any other
	// active install keeps the claim with its (dead) owner — that is
	// the existing fail-safe — and pending/error/idle states clear or
	// keep it as before.
	if ota, err := s.client.HGetAll("ota"); err == nil {
		s.reconcileRebootOwner(ota)
	}

	// Give the dispatcher a stable initial state before any monitor can
	// request a transition.
	stableDone := make(chan struct{})
	close(stableDone)
	s.mu.Lock()
	s.currentOp = &operation{
		target: "normal",
		ctx:    ctx,
		cancel: func() {},
		done:   stableDone,
	}
	s.mu.Unlock()

	s.usbCtrl.StartMonitoring()

	go s.detachLoop(ctx)

	if err := s.startBrakeExitListener(); err != nil {
		return fmt.Errorf("failed to start brake exit listener: %w", err)
	}

	go func() {
		<-ctx.Done()
		s.usbCtrl.StopMonitoring()
	}()

	// Seed the usb hash with the baseline state so readers (e.g. `lsc usb
	// status`) see a real value instead of an empty hash on a boot where no
	// mode change has happened yet. Writing mode=normal also reconciles any
	// stale mode=ums left in Redis if the scooter rebooted mid-session, since
	// the controller always starts in normal mode. NoPublish keeps boot from
	// emitting a spurious change notification; the watcher's StartWithSync
	// below reads the hash directly regardless.
	if err := s.publisher.SetMany(map[string]any{
		"mode":   s.usbCtrl.GetCurrentMode(),
		"status": "idle",
	}, ipc.Sync(), ipc.NoPublish()); err != nil {
		return fmt.Errorf("failed to seed usb hash: %w", err)
	}

	// StartWithSync is non-blocking: it subscribes to the Redis channel,
	// syncs current hash state, then processes messages in a goroutine.
	if err := s.watcher.StartWithSync(); err != nil {
		return fmt.Errorf("failed to start hash watcher: %w", err)
	}

	log.Println("UMS service running, waiting for mode changes...")
	<-ctx.Done()
	return nil
}

// detachLoop reads USB detach signals from the controller and handles
// the mode transition back to normal. Running in its own goroutine
// ensures the service mutex is acquired cleanly without reentrancy.
func (s *Service) detachLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.usbCtrl.DetachCh():
			s.onDeviceDetached()
		}
	}
}

func (s *Service) handleModeChange(mode string) error {
	switch mode {
	case "ums", "ums-by-dbc", "normal":
		// Mode changes run asynchronously; transition failures are logged by
		// runOperation rather than returned to the hash watcher.
		s.requestMode(mode)
		return nil
	default:
		prevMode := s.usbCtrl.GetCurrentMode()
		s.setResult(resultError, "rejected unsupported USB mode %q; remaining in %s", mode, prevMode)
		if err := s.publisher.Set("mode", prevMode, ipc.Sync()); err != nil {
			return fmt.Errorf("unknown mode %q and failed to restore mode %q: %w", mode, prevMode, err)
		}
		return fmt.Errorf("unknown mode: %s", mode)
	}
}

// enteringUMSFromNormal reports whether this UMS entry hands the drive over
// fresh from normal mode. A re-entry while a UMS variant is already exporting
// (ums -> ums-by-dbc) must not sweep the drive: the drive was never handed
// back, so host-written files there have not been imported yet.
func enteringUMSFromNormal(prevMode string) bool {
	return prevMode != "ums" && prevMode != "ums-by-dbc"
}

func isUMSTarget(target string) bool {
	return target == "ums" || target == "ums-by-dbc"
}

// opDone reports whether op has completed. Callers hold s.mu.
func opDone(op *operation) bool {
	if op == nil {
		return true
	}
	select {
	case <-op.done:
		return true
	default:
		return false
	}
}

// requestMode serializes mode changes. A replacement waits until the previous
// operation has torn down before its operation is installed and run.
func (s *Service) requestMode(target string) {
	s.dispatchMu.Lock()
	defer s.dispatchMu.Unlock()

	s.mu.Lock()
	current := s.currentOp
	currentDone := opDone(current)
	if current != nil && !currentDone && current.target == target {
		s.mu.Unlock()
		return
	}
	if current != nil && currentDone && s.modeReachedLocked(target) {
		s.mu.Unlock()
		return
	}
	if current != nil && currentDone && isUMSTarget(target) && s.umsModeType != "" {
		// The host still has the drive: re-running prep would fsck and mount
		// the FAT image read-write underneath it.
		s.switchUMSVariantLocked(target)
		s.mu.Unlock()
		return
	}

	var oldDone chan struct{}
	publishIdle := false
	if current != nil && !currentDone {
		current.cancel()
		oldDone = current.done
		publishIdle = target == "normal" && isUMSTarget(current.target) && s.umsModeType == ""
	}
	s.mu.Unlock()

	if publishIdle {
		s.publishIdle()
	}
	if oldDone != nil {
		<-oldDone
	}

	opCtx, cancel := context.WithCancel(s.serviceCtx)
	op := &operation{
		target: target,
		ctx:    opCtx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	s.mu.Lock()
	if isUMSTarget(target) && s.rebootWatcher != nil {
		log.Println("Cancelling pending reboot watcher (re-entering UMS)")
		s.rebootWatcher()
		s.rebootWatcher = nil
		if s.rebootClaim == claimAwaiter {
			s.rebootClaim = claimOrphaned
		}
	}
	s.currentOp = op
	s.mu.Unlock()
	go s.runOperation(op)
}

// switchUMSVariantLocked changes the detach policy of an attached UMS gadget
// without touching the exported drive. Callers hold s.mu.
func (s *Service) switchUMSVariantLocked(target string) {
	waitingForPC := s.detachCount > 0
	s.umsModeType = target
	s.detachCount = 0
	if waitingForPC {
		s.setLEDs(ledsUMSActive)
	}
	log.Printf("Switched UMS variant to %s; drive stays exported", target)
}

// modeReachedLocked reports whether the gadget has achieved target. Callers
// hold s.mu; operation targets are intent and are not proof of success.
func (s *Service) modeReachedLocked(target string) bool {
	if target == "normal" {
		return s.umsModeType == ""
	}
	return s.umsModeType == target
}

func (s *Service) runOperation(op *operation) {
	defer close(op.done)
	defer s.settleOrphanedRebootClaim(op)
	if op.ctx.Err() != nil {
		return
	}

	switch op.target {
	case "ums", "ums-by-dbc":
		if err := s.runUMSOp(op); err != nil {
			log.Printf("Error switching to UMS mode: %v", err)
		}
	case "normal":
		if err := s.runNormalOp(op); err != nil {
			log.Printf("Error switching to normal mode: %v", err)
		}
	default:
		log.Printf("Unknown mode operation target: %s", op.target)
	}
}

func (s *Service) runUMSOp(op *operation) error {
	mounted := false
	defer func() {
		if op.ctx.Err() != nil && mounted {
			if err := s.diskMgr.Unmount(); err != nil {
				log.Printf("Error unmounting USB drive after cancelled prep: %v", err)
			}
		}
	}()
	cancelled := func() bool { return op.ctx.Err() != nil }

	s.mu.Lock()
	if cancelled() {
		s.mu.Unlock()
		return nil
	}
	// Serialize status publication with cancellation so a cancelled prep
	// cannot overwrite the dispatcher's immediate idle publication.
	s.setStatus("preparing")
	s.mu.Unlock()
	if _, err := s.client.Del("usb:log"); err != nil {
		log.Printf("Warning: failed to clear usb:log: %v", err)
	}
	s.clearResult()

	if cancelled() {
		return nil
	}
	if err := s.diskMgr.Mount(); err != nil {
		if s.publishUMSFailureIfActive(op, "could not prepare the USB drive: %v", err) {
			return fmt.Errorf("failed to mount drive: %w", err)
		}
		return nil
	}
	mounted = true
	mountPoint := s.diskMgr.GetMountPoint()
	// Recompute after any previous operation has finished so its achieved mode
	// determines whether stale files must be discarded.
	discardStale := enteringUMSFromNormal(s.usbCtrl.GetCurrentMode())

	type prepStep struct {
		errorLog string
		run      func() error
	}
	steps := []prepStep{
		{"Error copying settings to USB", func() error { return s.settingsLdr.CopyToUSB(op.ctx, mountPoint) }},
		{"Error preparing update directory", func() error {
			return s.updateLdr.PrepareUSB(op.ctx, mountPoint, discardStale, umslog.New(s.client))
		}},
		{"Error preparing maps directory", func() error { return s.mapsUpdater.PrepareUSB(op.ctx, mountPoint) }},
		{"Error preparing wireguard directory", func() error { return s.wgManager.PrepareUSB(op.ctx, mountPoint) }},
		{"Error copying wireguard configs to USB", func() error { return s.wgManager.CopyToUSB(op.ctx, mountPoint) }},
		{"Error preparing radio-gaga directory", func() error { return s.radioGagaMgr.PrepareUSB(op.ctx, mountPoint) }},
		{"Error copying radio-gaga config to USB", func() error { return s.radioGagaMgr.CopyToUSB(op.ctx, mountPoint) }},
		{"Error preparing uplink-service directory", func() error { return s.uplinkMgr.PrepareUSB(op.ctx, mountPoint) }},
		{"Error copying uplink-service config to USB", func() error { return s.uplinkMgr.CopyToUSB(op.ctx, mountPoint) }},
		// onboot export is deliberately short and stays uncancellable.
		{"Error copying onboot.sh to USB", func() error { return s.onbootMgr.CopyToUSB(mountPoint) }},
		{"Error preparing log-bundles directory", func() error { return s.logBundlesMgr.PrepareUSB(op.ctx, mountPoint) }},
		{"Error copying log bundles to USB", func() error { return s.logBundlesMgr.CopyToUSB(op.ctx, mountPoint) }},
		{"Error collecting diagnostics to USB", func() error { s.diagnostics.CollectToUSB(op.ctx, mountPoint); return nil }},
		{"Error preparing scripts directory", func() error { return s.scriptRunner.PrepareUSB(op.ctx, mountPoint) }},
	}
	for _, step := range steps {
		if cancelled() {
			return nil
		}
		if err := step.run(); err != nil && !cancelled() {
			log.Printf("%s: %v", step.errorLog, err)
		}
	}

	if cancelled() {
		return nil
	}
	if err := s.diskMgr.Unmount(); err != nil {
		if s.publishUMSIdleIfActive(op) {
			return fmt.Errorf("failed to unmount drive: %w", err)
		}
		return nil
	}
	mounted = false
	if cancelled() {
		return nil
	}

	// Serialize the final gadget transition with cancellation. A request that
	// wins this lock cancels the prep before it can publish active or attach UMS.
	s.mu.Lock()
	if cancelled() {
		s.mu.Unlock()
		return nil
	}
	// Publish status BEFORE switching USB — DBC can still read Redis via g_ether.
	s.setStatus("active")
	s.setLEDs(ledsUMSActive)
	if err := s.usbCtrl.SwitchMode("ums"); err != nil {
		s.setStatus("idle")
		s.setLEDs(ledsOff)
		s.mu.Unlock()
		return fmt.Errorf("failed to switch to UMS mode: %w", err)
	}

	s.umsModeType = op.target
	s.detachCount = 0
	s.mu.Unlock()
	log.Printf("Switched to UMS mode (type: %s)", op.target)
	return nil
}

func (s *Service) runNormalOp(op *operation) error {
	return s.runSwitchToNormal(s.usbCtrl.GetCurrentMode())
}

func (s *Service) runSwitchToNormal(prevMode string) error {
	s.setLEDs(ledsOff)

	s.mu.Lock()
	if err := s.usbCtrl.SwitchMode("normal"); err != nil {
		s.mu.Unlock()
		return fmt.Errorf("failed to switch to normal mode: %w", err)
	}
	s.umsModeType = ""
	s.mu.Unlock()

	if prevMode != "ums" {
		s.setStep("")
		s.setStatus("idle")
		return nil
	}

	s.setStatus("processing")

	if err := s.diskMgr.Mount(); err != nil {
		s.setResult(resultError, "could not read the USB drive: %v", err)
		s.setStep("")
		s.setStatus("idle")
		return fmt.Errorf("failed to mount drive: %w", err)
	}

	ctx := context.Background()
	mountPoint := s.diskMgr.GetMountPoint()
	logger := umslog.New(s.client)

	needDBC, err := s.checkIfDBCNeeded(mountPoint)
	if err != nil {
		// Abort before per-file processing and before the drive is
		// cleaned: the staged artifacts stay on the drive and are
		// imported by the next detach instead of being silently lost.
		logger.Error("dbc", "scan failed: %v", err)
		log.Printf("Error scanning the USB drive: %v", err)
		s.setResult(resultError, "could not scan the USB drive: %v", err)
		s.setStep("")
		s.setStatus("idle")
		if umountErr := s.diskMgr.Unmount(); umountErr != nil {
			log.Printf("Error unmounting USB drive after scan failure: %v", umountErr)
		}
		return fmt.Errorf("scan the USB drive: %w", err)
	}

	if needDBC {
		if err := s.dbcInterface.Enable(ctx); err != nil {
			logger.Error("dbc", "Failed to enable: %v", err)
			log.Printf("Warning: failed to enable DBC: %v", err)
		} else {
			logger.Logf("dbc", "enabled")
		}
	}

	s.setStep("settings")
	settingsChanged := false
	if changed, err := s.settingsLdr.CopyFromUSB(ctx, mountPoint); err != nil {
		logger.Error("settings", "%v", err)
		log.Printf("Error processing settings: %v", err)
	} else {
		logger.Logf("settings", "done (changed=%v)", changed)
		settingsChanged = changed
	}

	s.setStep("wireguard")
	wgChanged := false
	if changed, err := s.wgManager.SyncFromUSB(ctx, mountPoint); err != nil {
		logger.Error("wireguard", "%v", err)
		log.Printf("Error processing wireguard configs: %v", err)
	} else {
		logger.Logf("wireguard", "done (changed=%v)", changed)
		wgChanged = changed
	}

	s.setStep("radio-gaga")
	radioGagaChanged := false
	if changed, err := s.radioGagaMgr.CopyFromUSB(ctx, mountPoint); err != nil {
		logger.Error("radio-gaga", "%v", err)
		log.Printf("Error processing radio-gaga config: %v", err)
	} else {
		logger.Logf("radio-gaga", "done (changed=%v)", changed)
		radioGagaChanged = changed
	}

	s.setStep("uplink-service")
	uplinkChanged := false
	if changed, err := s.uplinkMgr.CopyFromUSB(ctx, mountPoint); err != nil {
		logger.Error("uplink-service", "%v", err)
		log.Printf("Error processing uplink-service config: %v", err)
	} else {
		logger.Logf("uplink-service", "done (changed=%v)", changed)
		uplinkChanged = changed
	}

	s.setStep("onboot")
	if changed, err := s.onbootMgr.CopyFromUSB(mountPoint); err != nil {
		logger.Error("onboot", "%v", err)
		log.Printf("Error processing onboot.sh: %v", err)
	} else {
		logger.Logf("onboot", "done (changed=%v)", changed)
	}

	s.setStep("updates")
	queued, err := s.updateLdr.ProcessUpdates(ctx, s.config.MenderTransferTimeout, logger, mountPoint)
	if err != nil {
		logger.Error("updates", "%v", err)
		log.Printf("Error processing updates: %v", err)
	} else {
		logger.Logf("updates", "done")
	}
	// Report a refusal regardless of whether the other board's processing
	// returned an error: the refusal is appended to queued before any DBC work
	// runs, so it is available on both paths and must not be dropped.
	if len(queued.Refused) > 0 {
		s.reportRefusals(queued.Refused)
	}
	logger.ClearProgress()

	s.setStep("maps")
	if err := s.mapsUpdater.ProcessMaps(ctx, s.config.MapTransferTimeout, logger, mountPoint); err != nil {
		logger.Error("maps", "%v", err)
		log.Printf("Error processing maps: %v", err)
	} else {
		logger.Logf("maps", "done")
	}
	logger.ClearProgress()

	s.setStep("scripts")
	if err := s.scriptRunner.ProcessScripts(ctx, s.config.ScriptTransferTimeout, logger, mountPoint); err != nil {
		logger.Error("scripts", "%v", err)
		log.Printf("Error processing scripts: %v", err)
	}
	logger.ClearProgress()

	if settingsChanged || wgChanged {
		restartUnit(logger, "librescoot-settings.service")
	}
	if radioGagaChanged {
		restartUnit(logger, "radio-gaga.service")
	}
	if uplinkChanged {
		restartUnit(logger, "librescoot-uplink.service")
	}

	if err := logger.WriteToFile(filepath.Join(mountPoint, "ums_log.txt")); err != nil {
		log.Printf("Error writing log file: %v", err)
	}

	s.runPostCycleCleanup()

	if err := s.diskMgr.CleanDrive(); err != nil {
		log.Printf("Error cleaning USB drive: %v", err)
	}

	if err := s.diskMgr.Unmount(); err != nil {
		log.Printf("Error unmounting USB drive: %v", err)
	}

	if needDBC {
		if err := s.dbcInterface.Disable(); err != nil {
			log.Printf("Warning: failed to disable DBC: %v", err)
		}
	}

	s.setStep("")

	if err == nil && (queued.MDB || queued.DBC) {
		// Hand off to the awaiter goroutine. It owns setStatus
		// transitions from "awaiting-reboot" back to "idle".
		// On ProcessUpdates error we skip the watcher even if some
		// pushes were staged — the partial state would confuse a
		// user who only sees the error in usb:log.
		s.startRebootWatcher(queued)
	} else {
		s.setStatus("idle")
	}
	log.Println("Switched to normal mode and processed files")

	return nil
}

// startRebootWatcher launches a goroutine that subscribes to the ota
// hash, performs the queued install LPushes, waits for completion, and
// triggers a reboot.
func (s *Service) startRebootWatcher(queued update.Queued) {
	s.mu.Lock()
	ctx, cancel := context.WithCancel(s.serviceCtx)
	s.rebootWatcher = cancel
	s.rebootGen++
	myGen := s.rebootGen
	s.mu.Unlock()
	s.setStatus("awaiting-reboot")
	go s.awaitInstallsAndReboot(ctx, queued, myGen)
}

func (s *Service) awaitInstallsAndReboot(ctx context.Context, queued update.Queued, myGen int) {
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		// If a newer goroutine has been started, leave its state
		// alone — we're a zombie from a cancelled cycle.
		if s.rebootGen != myGen {
			return
		}
		s.rebootWatcher = nil
		// If we were cancelled externally, requestMode already owns the
		// status field; don't clobber it.
		if ctx.Err() == nil {
			s.setStep("")
			s.setStatus("idle")
		}
	}()

	logger := umslog.New(s.client)

	// Terminal results must carry a refusal from the same mixed drop. The
	// loader records a refusal before the other board installs, but the
	// awaiter's final write happens later and would otherwise replace
	// usb.last-result (error) with the install outcome alone.
	setResult := func(result, format string, args ...any) {
		s.setResult(result, "%s", withRefusalDetail(fmt.Sprintf(format, args...), queued.Refused))
	}

	// update-service normally owns MDB reboot scheduling. Claim it before
	// publishing install requests so combined imports cannot reboot the MDB
	// while the DBC is still rebooting, verifying, or committing. An awaiter
	// also inherits a claim orphaned by an earlier, superseded cycle.
	rebootPushed := false
	if s.acquireRebootClaim(ctx, queued.MDB) {
		stopRenewal := func() {}
		defer func() {
			stopRenewal()
			s.finishRebootClaim(ctx, rebootPushed)
		}()
		if err := writeRebootClaim(s.client); err != nil {
			setResult(resultError, "%v", err)
			return
		}
		stopRenewal = s.renewRebootClaim()
	}

	source, err := update.NewIPCOTASource(s.client)
	if err != nil {
		logger.Error("reboot", "subscribe to ota hash: %v", err)
		log.Printf("awaiter: subscribe failed: %v", err)
		setResult(resultError, "could not watch the ota hash: %v", err)
		return
	}
	// Recording keeps the observed status history so a failed wait can
	// be re-checked against what actually happened (InstallRecovered).
	rec := update.NewRecordingSource(source)
	// rec.Stop closes the recording pump and forwards to source.Stop,
	// so both exit at the end of every cycle.
	defer rec.Stop()

	for _, p := range queued.PendingPushes {
		if _, perr := s.client.LPush(p.Channel, p.Value); perr != nil {
			logger.Error("reboot", "LPush %s failed: %v", p.Channel, perr)
			log.Printf("awaiter: LPush %s failed: %v", p.Channel, perr)
			setResult(resultError, "could not queue install on %s: %v", p.Channel, perr)
			return
		}
		logger.Logf("reboot", "queued %s", p.Channel)
	}

	pending := update.RequiredComponents(queued)
	onPending := func(components []string) {
		pending = components
		s.setStep("waiting-" + strings.Join(components, "+"))
	}

	if err := update.WaitForCompletion(ctx, rec, queued, installAwaitTimeout, installOverallCap, onPending); err != nil {
		if !errors.Is(err, context.Canceled) && update.InstallRecovered(rec, queued) {
			// The wait gave up, but the recording shows every queued
			// install actually recovered to its completed state (bench:
			// a transient DBC error flip made the old code retain the
			// reboot-owner claim while the MDB sat at pending-reboot,
			// deadlocking update-service). Finish the cycle normally.
			logger.Logf("reboot", "wait ended with %v but installs recovered; completing the reboot", err)
			log.Printf("awaiter: %v, but installs recovered; completing reboot", err)
		} else {
			logger.Error("reboot", "skip: %v", err)
			log.Printf("awaiter: skip reboot: %v", err)
			switch {
			case errors.Is(err, context.Canceled):
				// A new UMS entry clears the superseded result.
			case errors.Is(err, context.DeadlineExceeded):
				setResult(resultTimeout, "install did not finish within %s (still waiting on %s)",
					installOverallCap, strings.Join(pending, ", "))
			default:
				setResult(resultInstallError, "%v", err)
			}
			return
		}
	}

	if queued.DBC && !queued.MDB {
		setResult(resultRebootTriggered, "DBC reboot completed")
		logger.Logf("reboot", "DBC reboot completed by update-service")
		log.Println("awaiter: DBC reboot completed by update-service")
		return
	}

	// Nothing installed on the MDB, so there is nothing to reboot into.
	if !update.MDBRebootNeeded(queued, rec) {
		setResult(resultNothingToInstall, "staged updates resolved to nothing applicable; nothing installed")
		logger.Logf("reboot", "no MDB install to reboot into; finishing without a reboot")
		log.Println("awaiter: no MDB install to reboot into; finishing without a reboot")
		return
	}

	s.setStep("waiting-vehicle-state")

	state, err := s.client.HGet("vehicle", "state")
	if err != nil {
		logger.Error("reboot", "skip: failed to read vehicle state: %v", err)
		log.Printf("awaiter: failed to read vehicle state: %v", err)
		setResult(resultError, "could not read vehicle state: %v", err)
		return
	}
	if !rebootAllowedVehicleStates[state] {
		logger.Logf("reboot", "skip: vehicle state %q not in allowed set", state)
		log.Printf("awaiter: skip reboot, vehicle state is %q", state)
		setResult(resultVehicleState,
			"install is staged but the reboot was skipped: vehicle state %q does not allow it", state)
		return
	}

	// Installation is complete and the safety gate has passed. Expose the
	// short final phase explicitly so the dashboard does not keep describing
	// an already-finished install as merely awaiting a reboot.
	s.setStatus("rebooting")
	// Give the DBC enough time to paint the final state before its power-off
	// command is consumed. This runs only in the background awaiter.
	time.Sleep(500 * time.Millisecond)

	if _, err := s.client.LPush("scooter:power", "reboot"); err != nil {
		logger.Error("reboot", "LPush scooter:power reboot failed: %v", err)
		log.Printf("awaiter: failed to trigger MDB reboot: %v", err)
		setResult(resultError, "could not trigger the MDB reboot: %v", err)
		return
	}
	rebootPushed = true
	setResult(resultRebootTriggered, "MDB reboot triggered")
	logger.Logf("reboot", "MDB reboot triggered")
	log.Println("awaiter: MDB reboot triggered")
}

// ownerAction is what reconcileRebootOwner should do with a stale
// reboot-owner claim found at startup.
type ownerAction int

const (
	// ownerKeep leaves the claim in place: an install is genuinely
	// still active, or a completed one cannot safely be adopted yet.
	ownerKeep ownerAction = iota
	// ownerClear removes the claim: nothing is pending any more.
	ownerClear
	// ownerAdopt means the MDB install completed while the previous
	// process was dying; the restarted service must clear the claim
	// and finish the reboot itself.
	ownerAdopt
)

// decideRebootOwnerAction classifies a startup ota snapshot. owner is
// the Redis reboot-owner value; ownerHeld reports whether the on-disk
// claim marker exists.
func decideRebootOwnerAction(mdb, dbc, owner string, ownerHeld bool) ownerAction {
	if !ownerHeld && owner != "ums" {
		return ownerKeep
	}
	switch {
	case mdb == "pending-reboot":
		switch dbc {
		case "downloading", "preparing", "installing", "pending-reboot":
			// The DBC is still mid-install; adopting now would reboot
			// the MDB out from under a live combined activation.
			return ownerKeep
		default:
			return ownerAdopt
		}
	case mdb == "downloading" || mdb == "preparing" || mdb == "installing":
		return ownerKeep
	case mdb == "" || mdb == "idle" || mdb == "error" || mdb == "staged-noop":
		if dbc == "downloading" || dbc == "preparing" || dbc == "installing" || dbc == "pending-reboot" {
			// A DBC install may still be activating; keep the fail-safe
			// claim until it settles.
			return ownerKeep
		}
		// A staged no-op leaves nothing installed, so the claim is settled.
		return ownerClear
	default:
		return ownerKeep
	}
}

// clearRebootOwner removes the claim from Redis and from disk.
func (s *Service) clearRebootOwner() {
	if err := s.client.HSet("ota", "reboot-owner:mdb", ""); err != nil {
		log.Printf("Failed to clear MDB reboot ownership: %v", err)
		return
	}
	if err := os.Remove(mdbRebootOwnerPath); err != nil && !os.IsNotExist(err) {
		log.Printf("Failed to clear MDB reboot owner file: %v", err)
	}
}

// writeRebootClaim persists the claim on disk, where update-service checks
// it first, and in Redis.
func writeRebootClaim(client *ipc.Client) error {
	if err := os.MkdirAll(filepath.Dir(mdbRebootOwnerPath), 0o755); err != nil {
		return fmt.Errorf("could not create MDB reboot owner directory: %w", err)
	}
	if err := os.WriteFile(mdbRebootOwnerPath, []byte("ums\n"), 0o644); err != nil {
		return fmt.Errorf("could not persist MDB reboot ownership: %w", err)
	}
	if err := client.HSet("ota", "reboot-owner:mdb", "ums"); err != nil {
		return fmt.Errorf("could not claim MDB reboot ownership: %w", err)
	}
	return nil
}

// renewRebootClaim re-asserts the Redis claim until the returned stop
// function is called. Redis is volatile; a flush must not hand MDB reboot
// ownership back to update-service in the middle of a combined activation.
func (s *Service) renewRebootClaim() func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := s.client.HSet("ota", "reboot-owner:mdb", "ums"); err != nil {
					log.Printf("awaiter: failed to renew MDB reboot ownership: %v", err)
				}
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

// acquireRebootClaim makes the awaiter responsible for the claim when it
// queued an MDB install or an orphaned claim is waiting for an owner.
func (s *Service) acquireRebootClaim(ctx context.Context, mdbQueued bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || (!mdbQueued && s.rebootClaim != claimOrphaned) {
		return false
	}
	s.rebootClaim = claimAwaiter
	return true
}

// finishRebootClaim settles the claim when its awaiter ends. A cancelled
// awaiter leaves it held: a UMS re-entry has already orphaned it, and a
// service stop leaves it to startup reconciliation.
func (s *Service) finishRebootClaim(ctx context.Context, rebootPushed bool) {
	s.mu.Lock()
	owned := s.rebootClaim == claimAwaiter && ctx.Err() == nil
	if owned {
		s.rebootClaim = claimNone
	}
	s.mu.Unlock()
	if !owned {
		return
	}
	if rebootPushed {
		s.clearRebootOwner()
		return
	}
	s.settleRebootOwner()
}

// settleOrphanedRebootClaim settles an orphaned claim once op ends with no
// UMS session attached and no awaiter to inherit it. A cancelled op is being
// superseded; the operation replacing it decides.
func (s *Service) settleOrphanedRebootClaim(op *operation) {
	s.mu.Lock()
	settle := s.rebootClaim == claimOrphaned && op.ctx.Err() == nil &&
		s.umsModeType == "" && s.rebootWatcher == nil
	if settle {
		s.rebootClaim = claimNone
	}
	s.mu.Unlock()
	if settle {
		s.settleRebootOwner()
	}
}

// settleRebootOwner releases a claim whose owner stopped waiting. A completed
// MDB install is rebooted here, under the same vehicle-state gate as the
// awaiter, because update-service already skipped it; anything still
// installing goes back to update-service, which reboots it when it finishes.
func (s *Service) settleRebootOwner() {
	ota, err := s.client.HGetAll("ota")
	if err == nil && decideRebootOwnerAction(ota["status:mdb"], ota["status:dbc"], "ums", true) == ownerAdopt {
		if err := s.rebootAdoptedInstall(); err != nil {
			log.Printf("Not rebooting into the completed MDB install: %v", err)
		}
	}
	s.clearRebootOwner()
}

// rebootAdoptedInstall pushes the MDB reboot for a completed install whose
// awaiter is gone, if the vehicle state allows it.
func (s *Service) rebootAdoptedInstall() error {
	state, err := s.client.HGet("vehicle", "state")
	if err != nil {
		return fmt.Errorf("cannot read vehicle state: %w", err)
	}
	if !rebootAllowedVehicleStates[state] {
		return fmt.Errorf("vehicle state %q does not allow a reboot", state)
	}
	if _, err := s.client.LPush("scooter:power", "reboot"); err != nil {
		return fmt.Errorf("trigger the MDB reboot: %w", err)
	}
	log.Printf("Adopted completed MDB install (pending-reboot) and triggered the MDB reboot")
	return nil
}

// reconcileRebootOwner applies the startup decision for a stale claim.
func (s *Service) reconcileRebootOwner(ota map[string]string) {
	mdb := ota["status:mdb"]
	dbc := ota["status:dbc"]
	owner := ota["reboot-owner:mdb"]
	_, ownerFileErr := os.Stat(mdbRebootOwnerPath)
	ownerHeld := ownerFileErr == nil

	switch decideRebootOwnerAction(mdb, dbc, owner, ownerHeld) {
	case ownerKeep:
		if !ownerHeld && owner != "ums" {
			// Nothing was ever claimed here; nothing to keep or log.
			return
		}
		log.Printf("Keeping MDB reboot ownership: mdb=%q dbc=%q", mdb, dbc)
	case ownerClear:
		s.clearRebootOwner()
	case ownerAdopt:
		// Push the reboot before releasing the claim: a failed push must
		// not hand ownership back to update-service while the MDB still
		// sits at pending-reboot. A claim that lingers after a successful
		// push self-heals at the next restart (the install is then idle).
		if err := s.rebootAdoptedInstall(); err != nil {
			log.Printf("Keeping MDB reboot ownership: %v; a later restart or UMS cycle can adopt the completed install", err)
			return
		}
		s.clearRebootOwner()
	}
}

func (s *Service) checkIfDBCNeeded(mountPoint string) (bool, error) {
	updateDir := filepath.Join(mountPoint, "system-update")
	entries, err := readDirWithRetry(updateDir)
	if err != nil {
		return false, fmt.Errorf("scan %s: %w", updateDir, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() && update.IsDBCUpdateArtifact(entry.Name()) {
			log.Println("Found DBC update files, DBC needed")
			return true, nil
		}
	}

	mapsDir := filepath.Join(mountPoint, "maps")
	entries, err = readDirWithRetry(mapsDir)
	if err != nil {
		return false, fmt.Errorf("scan %s: %w", mapsDir, err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			filename := entry.Name()
			if strings.HasSuffix(filename, ".mbtiles") || maps.IsValhallaTilesArchive(filename) {
				log.Println("Found map files, DBC needed")
				return true, nil
			}
		}
	}

	dbcScript := filepath.Join(mountPoint, "scripts", "dbc.sh")
	if _, err := os.Stat(dbcScript); err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("stat %s: %w", dbcScript, err)
	} else if err == nil {
		log.Println("Found DBC script, DBC needed")
		return true, nil
	}

	log.Println("No DBC operations needed")
	return false, nil
}

// readDirWithRetry retries a directory listing: the FAT remount right
// after a UMS detach can briefly serve I/O errors, and a false "no DBC
// operations needed" here skips the DBC interface enable and later
// aborts the whole import pass. A directory that genuinely does not
// exist is an empty listing, not an error; any other error that
// survives the retries fails the scan so the caller aborts with the
// staged artifacts intact instead of silently importing nothing.
func readDirWithRetry(path string) ([]os.DirEntry, error) {
	var entries []os.DirEntry
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(200 * time.Millisecond)
		}
		entries, err = os.ReadDir(path)
		if err == nil {
			return entries, nil
		}
	}
	if os.IsNotExist(err) {
		return nil, nil
	}
	return nil, err
}

// onDeviceDetached is called from detachLoop when the USB monitor detects
// that the host has disconnected. It tracks the detach count to support
// the ums-by-dbc mode which requires two disconnects before switching back.
func (s *Service) onDeviceDetached() {
	s.mu.Lock()
	target, active := s.umsActiveOrPreparingLocked()
	if s.usbCtrl.GetCurrentMode() != "ums" || !active {
		s.mu.Unlock()
		return
	}
	s.detachCount++
	count := s.detachCount
	s.mu.Unlock()

	log.Printf("USB detach #%d detected (mode type: %s)", count, target)
	switch target {
	case "ums":
		log.Println("ums mode: switching to normal after disconnect")
		s.doSwitchToNormal()
	case "ums-by-dbc":
		if count == 1 {
			log.Println("ums-by-dbc mode: first disconnect, waiting for PC")
			s.setLEDs(ledsWaitingPC)
			return
		}
		log.Println("ums-by-dbc mode: second disconnect, switching to normal")
		s.doSwitchToNormal()
	}
}

// umsActiveOrPreparingLocked returns the achieved UMS variant, or an in-flight
// entry target before UMS has attached. Callers hold s.mu.
func (s *Service) umsActiveOrPreparingLocked() (string, bool) {
	if s.umsModeType != "" {
		return s.umsModeType, true
	}
	if current := s.currentOp; current != nil && !opDone(current) && isUMSTarget(current.target) {
		return current.target, true
	}
	return "", false
}

func (s *Service) umsActiveOrPreparing() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.umsActiveOrPreparingLocked()
}

// doSwitchToNormal preserves the existing callers while routing the exit
// through the dispatcher.
func (s *Service) doSwitchToNormal() {
	s.requestMode("normal")
	s.mu.Lock()
	s.detachCount = 0
	s.mu.Unlock()
	if err := s.publisher.Set("mode", "normal", ipc.Sync()); err != nil {
		log.Printf("Error updating Redis usb mode: %v", err)
	}
}

// LED fade indices (from /usr/share/led-curves/fades/)
const (
	fadeSmoothOff = 1 // fade1-smooth-off, ends at duty 6
	fadeDimOn     = 4 // fade4-brake-dim-on, ramps to duty 156
)

// Blinker LED channels (3,4,6,7) used as UMS indicators.
// Continuous on = distinguishable from normal parked state.
type ledPattern struct {
	channels []int
	fade     int
}

var (
	ledsUMSActive = ledPattern{channels: []int{3, 4, 6, 7}, fade: fadeDimOn}
	ledsWaitingPC = ledPattern{channels: []int{3, 4}, fade: fadeDimOn}
	ledsOff       = ledPattern{channels: nil, fade: fadeSmoothOff}
)

var allBlinkerChannels = []int{3, 4, 6, 7}

func (s *Service) setLEDs(p ledPattern) {
	onSet := make(map[int]bool)
	for _, ch := range p.channels {
		onSet[ch] = true
	}

	for _, ch := range allBlinkerChannels {
		fade := p.fade
		if !onSet[ch] {
			fade = fadeSmoothOff
		}
		if _, err := s.client.LPush("scooter:led:fade", fmt.Sprintf("%d:%d", ch, fade)); err != nil {
			log.Printf("Error setting LED channel %d: %v", ch, err)
		}
	}
}

func (s *Service) setStatus(status string) {
	if err := s.publisher.Set("status", status, ipc.Sync()); err != nil {
		log.Printf("Error publishing usb status %q: %v", status, err)
	}
}

// publishIdle atomically clears progress when a UMS preparation is cancelled.
func (s *Service) publishIdle() {
	if err := s.publisher.SetMany(map[string]any{
		"status": "idle",
		"step":   "",
	}, ipc.Sync()); err != nil {
		log.Printf("Error publishing idle USB status: %v", err)
	}
}

// publishUMSFailureIfActive serializes a terminal prep failure with
// cancellation so it cannot overwrite the dispatcher's idle publication.
func (s *Service) publishUMSFailureIfActive(op *operation, format string, args ...any) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op.ctx.Err() != nil {
		return false
	}
	s.setResult(resultError, format, args...)
	s.setStatus("idle")
	return true
}

func (s *Service) publishUMSIdleIfActive(op *operation) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op.ctx.Err() != nil {
		return false
	}
	s.setStatus("idle")
	return true
}

const (
	resultRebootTriggered  = "reboot-triggered"
	resultTimeout          = "timeout"
	resultInstallError     = "install-error"
	resultVehicleState     = "vehicle-state"
	resultError            = "error"
	resultNothingToInstall = "nothing-to-install"
)

func (s *Service) setResult(result, format string, args ...any) {
	detail := fmt.Sprintf(format, args...)
	if err := s.publisher.SetMany(map[string]any{
		"last-result":        result,
		"last-result-detail": detail,
		"last-result-time":   time.Now().Format(time.RFC3339),
	}, ipc.Sync()); err != nil {
		log.Printf("Error publishing usb result %q: %v", result, err)
	}
	log.Printf("UMS cycle result: %s (%s)", result, detail)
}

func (s *Service) clearResult() {
	if err := s.publisher.SetMany(map[string]any{
		"last-result":        "",
		"last-result-detail": "",
		"last-result-time":   "",
	}, ipc.Sync()); err != nil {
		log.Printf("Error clearing usb result: %v", err)
	}
}

// notificationTTL bounds how long a refusal stays on the dashboard. Within the
// scootui:notification ingress contract's 1000-60000 ms range.
const notificationTTL = 30000

// reportRefusals surfaces a refused staged update in the two places the loader
// cannot reach: usb.last-result so `lsc usb status` shows it, and a dashboard
// notification on the shared ingress channel. The loader already logged it.
// Only the refused board is skipped; any other board in the same drop still
// installs.
func (s *Service) reportRefusals(refusals []update.Refusal) {
	detail := refusalDetail(refusals)
	s.setResult(resultError, "%s", detail)
	s.publishNotification("Update refused", detail)
}

// refusalDetail renders refusals for usb.last-result-detail as
// "MDB: reason; DBC: reason".
func refusalDetail(refusals []update.Refusal) string {
	parts := make([]string, 0, len(refusals))
	for _, r := range refusals {
		parts = append(parts, fmt.Sprintf("%s: %s", strings.ToUpper(r.Board), r.Reason))
	}
	return strings.Join(parts, "; ")
}

// withRefusalDetail folds a refused board into a terminal result detail. A
// refusal is recorded when the drop is processed, but in a mixed cycle the
// awaiter later rewrites usb.last-result with the installing board's outcome,
// which would drop the refusal from `lsc usb status`. Appending it to every
// terminal detail keeps it visible to the end of the cycle.
func withRefusalDetail(detail string, refusals []update.Refusal) string {
	rd := refusalDetail(refusals)
	if rd == "" {
		return detail
	}
	if detail == "" {
		return rd
	}
	return detail + "; refused: " + rd
}

// publishNotification sends one external notification to the dashboard over the
// shipped scootui:notification ingress contract. Fire-and-forget: a dashboard
// that is off or disconnected must not fail a UMS cycle.
func (s *Service) publishNotification(title, body string) {
	data, err := json.Marshal(newNotification(title, body))
	if err != nil {
		log.Printf("Error encoding notification: %v", err)
		return
	}
	if _, err := s.client.Publish("scootui:notification", string(data), ipc.Sync()); err != nil {
		log.Printf("Error publishing notification: %v", err)
	}
}

// notification is the payload published on the shared scootui:notification
// ingress channel. The JSON field names, the id/source charset and the
// severity value are the ingress contract; TestNotificationPayload pins them.
type notification struct {
	ID       string `json:"id"`
	Source   string `json:"source"`
	Action   string `json:"action"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	Severity string `json:"severity"`
	TTLms    int    `json:"ttl_ms"`
}

// newNotification builds the refusal notification, applying the ingress
// title/body UTF-16 limits.
func newNotification(title, body string) notification {
	return notification{
		ID:       "ums-update-refused",
		Source:   "ums",
		Action:   "show",
		Title:    truncateUTF16(title, 120),
		Body:     truncateUTF16(body, 512),
		Severity: "error",
		TTLms:    notificationTTL,
	}
}

// truncateUTF16 cuts s to at most max UTF-16 code units, the ingress
// contract's limit for title and body.
func truncateUTF16(s string, max int) string {
	if max <= 0 {
		return ""
	}
	n := 0
	for i, r := range s {
		units := 1
		if r > 0xFFFF {
			units = 2 // surrogate pair
		}
		if n+units > max {
			return s[:i]
		}
		n += units
	}
	return s
}

func (s *Service) setStep(step string) {
	if err := s.publisher.Set("step", step, ipc.Sync()); err != nil {
		log.Printf("Error publishing usb step %q: %v", step, err)
	}
}

func (s *Service) runStartupCleanup() {
	if err := s.logBundlesMgr.PruneOldBundles(logBundleKeepCount); err != nil {
		log.Printf("Warning: failed to prune old log bundles: %v", err)
	}
	if err := s.updateLdr.CleanupStaleFiles(); err != nil {
		log.Printf("Warning: failed to clean up stale OTA files: %v", err)
	}
}

// runPostCycleCleanup runs after a UMS cycle has finished applying USB content.
func (s *Service) runPostCycleCleanup() {
	if err := s.logBundlesMgr.PruneOldBundles(logBundleKeepCount); err != nil {
		log.Printf("Warning: failed to prune old log bundles: %v", err)
	}
	if err := s.updateLdr.CleanupStaleFiles(); err != nil {
		log.Printf("Warning: failed to clean up stale OTA files: %v", err)
	}
}

func restartUnit(logger *umslog.Logger, unit string) {
	log.Printf("Restarting %s", unit)
	cmd := exec.Command("systemctl", "restart", unit)
	output, err := cmd.CombinedOutput()
	if err != nil {
		logger.Error(unit, "restart failed: %v", err)
		log.Printf("Failed to restart %s: %v, output: %s", unit, err, string(output))
		return
	}
	logger.Logf(unit, "restarted")
	log.Printf("Successfully restarted %s", unit)
}
