//go:build windows

package auth

import (
	"context"
	"encoding/binary"
	"sync"
	"time"
	"unsafe"

	log "github.com/sirupsen/logrus"
	"golang.org/x/sys/windows"
)

const (
	deviceNotifyCallback   = 2
	wtsCurrentServerHandle = 0
	wtsConnectState        = 8
	wtsClientProtocolType  = 16
	smRemoteSession        = 0x1000
)

// guidConsoleDisplayState is Win32 GUID_CONSOLE_DISPLAY_STATE ({6FE69556-704A-47A0-8F24-C28D936FDA47}).
var guidConsoleDisplayState = windows.GUID{
	Data1: 0x6fe69556,
	Data2: 0x704a,
	Data3: 0x47a0,
	Data4: [8]byte{0x8f, 0x24, 0xc2, 0x8d, 0x93, 0x6f, 0xda, 0x47},
}

type deviceNotifySubscribeParameters struct {
	Callback uintptr
	Context  uintptr
}

type powerBroadcastSettingHeader struct {
	PowerSetting windows.GUID
	DataLength   uint32
}

type batteryReportingScale struct {
	Granularity uint32
	Capacity    uint32
}

// systemPowerCapabilities mirrors Win32 SYSTEM_POWER_CAPABILITIES (winnt.h).
type systemPowerCapabilities struct {
	PowerButtonPresent        byte
	SleepButtonPresent        byte
	LidPresent                byte
	SystemS1                  byte
	SystemS2                  byte
	SystemS3                  byte
	SystemS4                  byte
	SystemS5                  byte
	HiberFilePresent          byte
	FullWake                  byte
	VideoDimPresent           byte
	ApmPresent                byte
	UpsPresent                byte
	ThermalControl            byte
	ProcessorThrottle         byte
	ProcessorMinThrottle      byte
	ProcessorMaxThrottle      byte
	FastSystemS4              byte
	Hiberboot                 byte
	WakeAlarmPresent          byte
	AoAc                      byte
	DiskSpinDown              byte
	HiberFileType             byte
	AoAcConnectivitySupported byte
	Spare3                    [6]byte
	SystemBatteriesPresent    byte
	BatteriesAreShortTerm     byte
	BatteryScale              [3]batteryReportingScale
	AcOnLineWake              uint32
	SoftLidWake               uint32
	RtcWake                   uint32
	MinDeviceWakeState        uint32
	DefaultLowLatencyWake     uint32
}

var (
	modPowrprof                                = windows.NewLazySystemDLL("powrprof.dll")
	procGetPwrCapabilities                     = modPowrprof.NewProc("GetPwrCapabilities")
	procPowerRegisterSuspendResumeNotification = modPowrprof.NewProc("PowerRegisterSuspendResumeNotification")
	procPowerSettingRegisterNotification       = modPowrprof.NewProc("PowerSettingRegisterNotification")
	modWtsapi32                                = windows.NewLazySystemDLL("wtsapi32.dll")
	procWTSEnumerateSessionsW                  = modWtsapi32.NewProc("WTSEnumerateSessionsW")
	procWTSFreeMemory                          = modWtsapi32.NewProc("WTSFreeMemory")
	procWTSQuerySessionInformationW            = modWtsapi32.NewProc("WTSQuerySessionInformationW")
	modUser32                                  = windows.NewLazySystemDLL("user32.dll")
	procGetSystemMetrics                       = modUser32.NewProc("GetSystemMetrics")

	defaultWindowsPowerState = newWindowsPowerState(time.Now, defaultWindowsResumeSettleDelay, false)

	windowsPowerMonitorOnce    sync.Once
	windowsSuspendResumeParams deviceNotifySubscribeParameters
	windowsDisplayStateParams  deviceNotifySubscribeParameters
	windowsSuspendResumeHandle uintptr
	windowsDisplayStateHandle  uintptr
)

func init() {
	initWindowsPowerMonitor()
}

func detectWindowsAoAc() bool {
	if errFind := procGetPwrCapabilities.Find(); errFind != nil {
		log.Debugf("windows power monitor: GetPwrCapabilities unavailable: %v", errFind)
		return false
	}
	var caps systemPowerCapabilities
	r1, _, _ := procGetPwrCapabilities.Call(uintptr(unsafe.Pointer(&caps)))
	if r1 == 0 {
		log.Debugf("windows power monitor: GetPwrCapabilities failed")
		return false
	}
	return caps.AoAc != 0
}

func enumerateWindowsSessions() ([]windowsSessionSnapshot, bool) {
	if errFind := procWTSEnumerateSessionsW.Find(); errFind != nil {
		return nil, false
	}
	if errFind := procWTSFreeMemory.Find(); errFind != nil {
		return nil, false
	}
	var rawSessions *windows.WTS_SESSION_INFO
	var count uint32
	if errEnum := windows.WTSEnumerateSessions(windows.Handle(wtsCurrentServerHandle), 0, 1, &rawSessions, &count); errEnum != nil {
		log.Debugf("windows power monitor: WTSEnumerateSessions failed: %v", errEnum)
		return nil, false
	}
	if rawSessions != nil {
		defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(rawSessions)))
	}
	if rawSessions == nil || count == 0 {
		return nil, true
	}
	entries := unsafe.Slice(rawSessions, int(count))
	snapshots := make([]windowsSessionSnapshot, 0, len(entries))
	for _, entry := range entries {
		snapshots = append(snapshots, windowsSessionSnapshot{
			sessionID:   entry.SessionID,
			stationName: windows.UTF16PtrToString(entry.WindowStationName),
			state:       entry.State,
		})
	}
	return snapshots, true
}

func queryWindowsSessionProtocolType(sessionID uint32) (uint16, bool) {
	if errFind := procWTSQuerySessionInformationW.Find(); errFind != nil {
		return 0, false
	}
	if errFind := procWTSFreeMemory.Find(); errFind != nil {
		return 0, false
	}
	var protocolPtr *uint16
	var bytesReturned uint32
	r1, _, _ := procWTSQuerySessionInformationW.Call(
		uintptr(wtsCurrentServerHandle),
		uintptr(sessionID),
		uintptr(wtsClientProtocolType),
		uintptr(unsafe.Pointer(&protocolPtr)),
		uintptr(unsafe.Pointer(&bytesReturned)),
	)
	if protocolPtr != nil {
		defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(protocolPtr)))
	}
	if r1 == 0 || protocolPtr == nil || bytesReturned < uint32(unsafe.Sizeof(uint16(0))) {
		return 0, false
	}
	return *protocolPtr, true
}

func detectWindowsCurrentProcessRemoteSession() bool {
	if errFind := procGetSystemMetrics.Find(); errFind != nil {
		return false
	}
	r1, _, _ := procGetSystemMetrics.Call(uintptr(smRemoteSession))
	return r1 != 0
}

func queryWindowsSessionConnectState(sessionID uint32) (uint32, bool) {
	if errFind := procWTSQuerySessionInformationW.Find(); errFind != nil {
		return 0, false
	}
	if errFind := procWTSFreeMemory.Find(); errFind != nil {
		return 0, false
	}
	var statePtr *uint32
	var bytesReturned uint32
	r1, _, _ := procWTSQuerySessionInformationW.Call(
		uintptr(wtsCurrentServerHandle),
		uintptr(sessionID),
		uintptr(wtsConnectState),
		uintptr(unsafe.Pointer(&statePtr)),
		uintptr(unsafe.Pointer(&bytesReturned)),
	)
	if statePtr != nil {
		defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(statePtr)))
	}
	if r1 == 0 || statePtr == nil || bytesReturned < uint32(unsafe.Sizeof(uint32(0))) {
		return 0, false
	}
	return *statePtr, true
}

func queryWindowsCurrentSessionConnectState() (uint32, bool) {
	return queryWindowsSessionConnectState(windowsWTSCurrentSession)
}

func detectWindowsActiveRemoteSession() bool {
	sessions, enumerated := enumerateWindowsSessions()
	return hasActiveRemoteWindowsSession(
		sessions,
		enumerated,
		queryWindowsSessionProtocolType,
		queryWindowsCurrentSessionConnectState,
		detectWindowsCurrentProcessRemoteSession,
	)
}

func initWindowsPowerMonitor() {
	windowsPowerMonitorOnce.Do(func() {
		defaultWindowsPowerState.setAoAc(detectWindowsAoAc())
		defaultWindowsPowerState.setRemoteSessionChecker(detectWindowsActiveRemoteSession)

		if errFind := procPowerRegisterSuspendResumeNotification.Find(); errFind != nil {
			log.Debugf("windows power monitor: PowerRegisterSuspendResumeNotification unavailable: %v", errFind)
		} else {
			windowsSuspendResumeParams = deviceNotifySubscribeParameters{
				Callback: windows.NewCallback(windowsSuspendResumeCallback),
			}
			r1, _, _ := procPowerRegisterSuspendResumeNotification.Call(
				uintptr(deviceNotifyCallback),
				uintptr(unsafe.Pointer(&windowsSuspendResumeParams)),
				uintptr(unsafe.Pointer(&windowsSuspendResumeHandle)),
			)
			if r1 != 0 {
				log.Debugf("windows power monitor: PowerRegisterSuspendResumeNotification failed with error %d", r1)
			}
		}

		if errFind := procPowerSettingRegisterNotification.Find(); errFind != nil {
			log.Debugf("windows power monitor: PowerSettingRegisterNotification unavailable: %v", errFind)
		} else {
			windowsDisplayStateParams = deviceNotifySubscribeParameters{
				Callback: windows.NewCallback(windowsPowerSettingCallback),
			}
			r1, _, _ := procPowerSettingRegisterNotification.Call(
				uintptr(unsafe.Pointer(&guidConsoleDisplayState)),
				uintptr(deviceNotifyCallback),
				uintptr(unsafe.Pointer(&windowsDisplayStateParams)),
				uintptr(unsafe.Pointer(&windowsDisplayStateHandle)),
			)
			if r1 != 0 {
				log.Debugf("windows power monitor: PowerSettingRegisterNotification(GUID_CONSOLE_DISPLAY_STATE) failed with error %d", r1)
			}
		}
	})
}

func dispatchWindowsSuspendResume(state *windowsPowerState, eventType uint32) {
	if state == nil {
		return
	}
	state.handleSuspendResume(eventType)
}

func dispatchWindowsPowerSetting(state *windowsPowerState, eventType uint32, setting unsafe.Pointer) {
	if state == nil || eventType != windowsPBTPowerSettingChange || setting == nil {
		return
	}
	hdr := (*powerBroadcastSettingHeader)(setting)
	if hdr.PowerSetting == guidConsoleDisplayState && hdr.DataLength >= 4 {
		dataPtr := (*[4]byte)(unsafe.Add(setting, unsafe.Sizeof(powerBroadcastSettingHeader{})))
		state.handleDisplayState(binary.LittleEndian.Uint32(dataPtr[:]))
	}
}

func windowsSuspendResumeCallback(_ uintptr, eventType uintptr, _ unsafe.Pointer) uintptr {
	dispatchWindowsSuspendResume(defaultWindowsPowerState, uint32(eventType))
	return 0
}

func windowsPowerSettingCallback(_ uintptr, eventType uintptr, setting unsafe.Pointer) uintptr {
	dispatchWindowsPowerSetting(defaultWindowsPowerState, uint32(eventType), setting)
	return 0
}

func checkWindowsRefreshReadinessWithState(ctx context.Context, state *windowsPowerState, label string) error {
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return errCtx
		}
		if ShouldSkipRefreshReadiness(ctx) {
			return nil
		}
	}
	if state == nil {
		return nil
	}
	if IsInboundRequestRefresh(ctx) {
		return state.checkInboundRequestReadiness(label)
	}
	return state.checkReadiness(label)
}

// CheckWindowsRefreshReadiness verifies that Windows is not suspended, in an
// unattended Modern Standby wake, or still within the post-resume settle window.
func CheckWindowsRefreshReadiness(ctx context.Context, label string) error {
	initWindowsPowerMonitor()
	return checkWindowsRefreshReadinessWithState(ctx, defaultWindowsPowerState, label)
}

// RecordWindowsUpstreamSuccess records a completed provider-scoped remote
// upstream request on Windows so continuously serving proxy workloads do not
// starve OAuth refreshes while the display is off in Modern Standby.
func RecordWindowsUpstreamSuccess(provider string, startedAt, completedAt time.Time) {
	initWindowsPowerMonitor()
	defaultWindowsPowerState.recordUpstreamSuccess(provider, startedAt, completedAt)
}
