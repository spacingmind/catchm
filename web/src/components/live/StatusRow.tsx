import { useEffect, useRef, useState } from "react"
import { useTranslation } from "react-i18next"
import i18next from "i18next"
import { AlertTriangle } from "lucide-react"
import { cn } from "cn"

import { SegmentedControl } from "@/components/settings/pieces"
import { StatusMessage } from "@/components/StatusMessage"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import {
  getAudioSources,
  getMeetingLevels,
  getSttStatus,
  setMeetingSource,
  type AudioSource,
  type Device,
  type EngineLevelsStatus,
  type MeetingLevels,
} from "@/lib/api"
import { formatOffset } from "@/lib/format"
import { sourceLabel, sourceShortLabel } from "@/lib/labels"
import { DEFAULT_DEVICE_VALUE, deviceSelectValue } from "@/lib/recordPrefs"
import { engineOptionName, isCloudEngine, sttNeed } from "@/lib/setup"

/** How often a Whisper meeting re-checks GET /api/stt/status. The
 *  Whisper engine always reports "streaming" in /levels, so a server
 *  that's down (or dies mid-meeting) only shows up here. */
const STT_CHECK_MS = 10_000

/** GET /api/meetings/{id}/levels polling rate (M21 §1: "~5 Hz"). */
const LEVELS_POLL_MS = 200

/** How long a source may sit near-zero before the "No signal" hint
 *  shows — long enough that normal pauses between sentences don't
 *  flicker it on and off. */
const NO_SIGNAL_AFTER_MS = 4000

/** How long the drops warning stays up after the last increase, so a
 *  single burst doesn't flash on and off between polls. */
const DROPS_WARNING_HOLD_MS = 5000

const SOURCES: AudioSource[] = ["mic", "system", "both"]

/** Shortcuts as the user would type them: ⌘ only on macOS (the key
 *  handlers accept either modifier). */
const IS_MAC = typeof navigator !== "undefined" && /Mac|iPhone|iPad/.test(navigator.platform)
const MOD = IS_MAC ? "⌘" : "Ctrl+"
const COMPACT_SHORTCUT = IS_MAC ? "⌘⇧L" : "Ctrl+Shift+L"

/** The Ctrl/⌘+1/2/3 source shortcuts, as a hover hint on the source
 *  control (SegmentedControl has no per-option tooltip). */
const sourceShortcutsHint = () =>
  i18next.t("statusRow.sourceShortcuts", {
    mod: MOD,
    mic: sourceLabel("mic"),
    system: sourceLabel("system"),
    both: sourceLabel("both"),
  })

/** What to do about an engine error, per engine: they fail for
 *  different reasons. */
function engineErrorHint(engine: string | undefined): string {
  if (isCloudEngine(engine)) return i18next.t("statusRow.hintCloud", { provider: engineOptionName(engine) })
  if (engine === "whisper") return i18next.t("statusRow.hintWhisper")
  if (engine === "tinyasr") return i18next.t("statusRow.hintTinyASR")
  return i18next.t("statusRow.hintGeneric")
}

/** A server message as a sentence, so a next step can follow it. */
function sentence(msg: string): string {
  const t = msg.trim()
  return /[.!?]$/.test(t) ? t : `${t}.`
}

const formatElapsed = (startedAt: string) => formatOffset(startedAt, new Date().toISOString())

/** Short pill label + tone for the engine state. The raw error text is
 *  shown in full on its own line, not squeezed into the pill. */
function engineStateLabel(engine: EngineLevelsStatus | undefined): { label: string; className: string } {
  if (!engine) {
    return { label: i18next.t("statusRow.engineChecking"), className: "border-border text-muted-foreground" }
  }
  switch (engine.state) {
    case "streaming":
      return { label: i18next.t("statusRow.engineOn"), className: "border-transparent bg-primary/15 text-primary" }
    case "connecting":
    case "reconnecting":
      return {
        label:
          engine.state === "connecting"
            ? i18next.t("statusRow.engineConnecting")
            : i18next.t("statusRow.engineReconnecting"),
        className: "border-warning/30 bg-warning/10 text-warning",
      }
    case "behind":
      return { label: i18next.t("statusRow.engineBehind"), className: "border-warning/30 bg-warning/10 text-warning" }
    case "error":
      return { label: i18next.t("statusRow.engineError"), className: "border-transparent bg-destructive/10 text-destructive" }
    default:
      return { label: i18next.t("statusRow.engineChecking"), className: "border-border text-muted-foreground" }
  }
}

/** Compact horizontal bar meter, filled by peak (0-1). Decorative — the
 *  "No signal" text carries the meaning for assistive tech. */
function LevelMeter({ label, levels, noSignal }: { label: string; levels: { rms: number; peak: number } | undefined; noSignal: boolean }) {
  const { t } = useTranslation()
  const fill = Math.min(1, Math.max(0, levels?.peak ?? 0))
  return (
    <div className="flex min-w-0 items-center gap-2 text-xs text-muted-foreground">
      <span className="w-16 shrink-0">{label}</span>
      <div aria-hidden="true" className="h-1.5 w-16 shrink-0 overflow-hidden rounded-full bg-muted">
        <div
          className="h-full origin-left rounded-full bg-primary motion-safe:transition-transform"
          style={{ transform: `scaleX(${fill})` }}
        />
      </div>
      {noSignal && <span className="shrink-0 text-muted-foreground">{t("statusRow.noSignal")}</span>}
    </div>
  )
}

interface StatusRowProps {
  meetingId: string
  startedAt: string
  /** The meeting's engine id (an SttEngine), for the error hint. */
  engine?: string
  /** Current input, owned by LiveMeeting so it survives this row
   *  unmounting (compact mode) and the compact strip can show it. */
  source: AudioSource
  /** Current mic device ID; "" = default device. */
  device: string
  /** Called after the server accepted a source or mic switch. */
  onSourceChange: (source: AudioSource, device: string) => void
  /** Shown as an "Open settings" button next to an engine error. */
  onOpenTranscriptionSettings?: () => void
  /** M21 §4: desktop-only compact overlay toggle. Omit both (or leave
   *  compactAvailable false) to render no button at all — a plain
   *  browser (catchm serve) never gets one, not just a disabled one. */
  compactAvailable?: boolean
  onToggleCompact?: () => void
}

export function StatusRow({
  meetingId,
  startedAt,
  engine: engineId,
  source,
  device,
  onSourceChange,
  onOpenTranscriptionSettings,
  compactAvailable,
  onToggleCompact,
}: StatusRowProps) {
  const { t } = useTranslation()
  const [elapsed, setElapsed] = useState(() => formatElapsed(startedAt))
  const [devices, setDevices] = useState<Device[]>([])
  const [systemAvailable, setSystemAvailable] = useState(false)
  const [systemReason, setSystemReason] = useState("")
  // The switch in flight (non-null = switching): the controls show the
  // requested value until the server answers, then snap to the real one.
  const [pending, setPending] = useState<{ source: AudioSource; device: string } | null>(null)
  const [switchError, setSwitchError] = useState<string | null>(null)

  const [levels, setLevels] = useState<MeetingLevels | null>(null)
  const [dropsWarning, setDropsWarning] = useState(false)
  const lastDropsRef = useRef({ ticks: 0, micChunks: 0, micSamples: 0, sysChunks: 0, sysSamples: 0 })
  const dropsWarningUntilRef = useRef(0)
  const lastSignalRef = useRef<{ mic: number; system: number }>({ mic: 0, system: 0 })

  // Elapsed time ticker.
  useEffect(() => {
    const id = setInterval(() => setElapsed(formatElapsed(startedAt)), 1000)
    return () => clearInterval(id)
  }, [startedAt])

  // Devices + system capability, for the source switch and mic select.
  // Whisper reachability (see STT_CHECK_MS): the plain reason while the
  // local server isn't answering, null when it is (or for other engines).
  const [whisperDown, setWhisperDown] = useState<string | null>(null)
  useEffect(() => {
    if (engineId !== "whisper") return
    let cancelled = false
    const check = () => {
      if (document.visibilityState !== "visible") return
      getSttStatus()
        .then((st) => {
          if (!cancelled) setWhisperDown(sttNeed(st, "whisper"))
        })
        .catch(() => undefined)
    }
    check()
    const id = window.setInterval(check, STT_CHECK_MS)
    return () => {
      cancelled = true
      window.clearInterval(id)
    }
  }, [engineId])

  useEffect(() => {
    let cancelled = false
    getAudioSources()
      .then((s) => {
        if (cancelled) return
        setDevices(s.mic_devices ?? [])
        setSystemAvailable(s.system?.supported === true)
        setSystemReason(s.system?.reason ?? "")
      })
      .catch(() => undefined)
    return () => {
      cancelled = true
    }
  }, [])

  // Level meters + drops + engine state: polled at ~5 Hz, paused while
  // the tab isn't visible (M21 §1).
  useEffect(() => {
    let cancelled = false
    let id: number | undefined

    const poll = () => {
      getMeetingLevels(meetingId)
        .then((lv) => {
          if (cancelled) return
          setLevels(lv)

          const now = Date.now()
          if ((lv.mic?.peak ?? 0) > 0.01) lastSignalRef.current.mic = now
          if ((lv.system?.peak ?? 0) > 0.01) lastSignalRef.current.system = now

          const prev = lastDropsRef.current
          const increased =
            lv.dropped_ticks > prev.ticks ||
            (lv.mic?.dropped_chunks ?? 0) > prev.micChunks ||
            (lv.mic?.dropped_samples ?? 0) > prev.micSamples ||
            (lv.system?.dropped_chunks ?? 0) > prev.sysChunks ||
            (lv.system?.dropped_samples ?? 0) > prev.sysSamples
          lastDropsRef.current = {
            ticks: lv.dropped_ticks,
            micChunks: lv.mic?.dropped_chunks ?? 0,
            micSamples: lv.mic?.dropped_samples ?? 0,
            sysChunks: lv.system?.dropped_chunks ?? 0,
            sysSamples: lv.system?.dropped_samples ?? 0,
          }
          if (increased) dropsWarningUntilRef.current = now + DROPS_WARNING_HOLD_MS
          setDropsWarning(now < dropsWarningUntilRef.current)
        })
        .catch(() => {
          if (!cancelled) setLevels(null)
        })
    }

    const start = () => {
      // Already polling: a repeated "visible" event must not stack a
      // second interval, which cleanup (holding only the last id)
      // would leak past unmount.
      if (id !== undefined) return
      poll()
      id = window.setInterval(poll, LEVELS_POLL_MS)
    }
    const stop = () => {
      if (id !== undefined) window.clearInterval(id)
      id = undefined
    }

    if (document.visibilityState === "visible") start()
    const onVisibility = () => {
      if (document.visibilityState === "visible") start()
      else stop()
    }
    document.addEventListener("visibilitychange", onVisibility)

    return () => {
      cancelled = true
      stop()
      document.removeEventListener("visibilitychange", onVisibility)
    }
  }, [meetingId])

  /** POST the switch. The server accepts the same source with a new
   *  device (it reopens the mic), so this also serves the mic select. */
  const switchInput = async (nextSource: AudioSource, nextDevice: string, what: "source" | "microphone") => {
    if (pending || (nextSource === source && nextDevice === device)) return
    setPending({ source: nextSource, device: nextDevice })
    setSwitchError(null)
    try {
      await setMeetingSource(meetingId, nextSource, nextSource === "system" ? undefined : nextDevice || undefined)
      onSourceChange(nextSource, nextDevice)
    } catch (err) {
      // 422: the old input stays live server-side — keep the old
      // selection here too and surface the reason inline.
      const reason = sentence(err instanceof Error ? err.message : String(err))
      setSwitchError(
        what === "source"
          ? i18next.t("statusRow.switchSourceFailed", { error: reason })
          : i18next.t("statusRow.switchMicFailed", { error: reason }),
      )
    } finally {
      setPending(null)
    }
  }

  const handleSourceChange = (next: AudioSource) => switchInput(next, device, "source")
  const handleDeviceChange = (value: string) =>
    switchInput(source, value === DEFAULT_DEVICE_VALUE ? "" : value, "microphone")

  // Ctrl/⌘+1/2/3 while the Live view is mounted (my-translator does
  // this); ignore when a modifier we don't handle is also held.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (!(e.ctrlKey || e.metaKey) || e.altKey || e.shiftKey) return
      const map: Record<string, AudioSource> = { "1": "mic", "2": "system", "3": "both" }
      const next = map[e.key]
      if (!next) return
      if ((next === "system" || next === "both") && !systemAvailable) return
      e.preventDefault()
      void handleSourceChange(next)
    }
    window.addEventListener("keydown", onKeyDown)
    return () => window.removeEventListener("keydown", onKeyDown)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [systemAvailable, source, device, pending])

  const shownSource = pending?.source ?? source
  const shownDevice = pending?.device ?? device
  const engineError = levels?.engine?.state === "error" ? levels.engine.error : undefined
  const engine = whisperDown && !engineError
    ? { label: t("statusRow.engineNotWorking"), className: "border-transparent bg-destructive/10 text-destructive" }
    : engineStateLabel(levels?.engine)
  const engineErrorText = engineError
    ? t("statusRow.errorStopped", { error: sentence(engineError), hint: engineErrorHint(engineId) })
    : whisperDown
      ? t("statusRow.whisperNotWorking", { reason: whisperDown })
      : null
  const unavailableReason = systemReason || i18next.t("statusRow.systemUnavailableFallback")
  const now = Date.now()
  const micNoSignal = source !== "system" && now - lastSignalRef.current.mic > NO_SIGNAL_AFTER_MS
  const sysNoSignal = source !== "mic" && now - lastSignalRef.current.system > NO_SIGNAL_AFTER_MS

  return (
    <div className="mb-4 grid gap-2 rounded-xl border border-border bg-card px-4 py-3">
      <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
        {/* role=timer is not announced every tick (implicit aria-live
            off); the sr-only prefix names the value when read. */}
        <span role="timer" className="font-mono text-sm tabular-nums text-muted-foreground">
          <span className="font-sans text-xs font-medium">{t("statusRow.elapsedSr")} </span>
          {elapsed}
        </span>

        <Badge
          role="status"
          variant="outline"
          className={cn("max-w-64", engine.className)}
          aria-describedby={engineErrorText ? "live-engine-error" : undefined}
        >
          <span className="truncate">{engine.label}</span>
        </Badge>

        {compactAvailable && onToggleCompact && (
          <Button
            size="sm"
            variant="outline"
            className="ml-auto"
            onClick={onToggleCompact}
            title={t("statusRow.compactTitle", { shortcut: COMPACT_SHORTCUT })}
            aria-keyshortcuts={IS_MAC ? "Meta+Shift+L" : "Control+Shift+L"}
          >
            {t("statusRow.miniWindow")}
          </Button>
        )}
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <span className="text-xs font-medium text-muted-foreground">{t("statusRow.audioSource")}</span>
        <div title={sourceShortcutsHint()}>
          <SegmentedControl
            id="live-source"
            label={t("statusRow.audioSource")}
            value={shownSource}
            onChange={(v) => void handleSourceChange(v)}
            options={SOURCES.map((value) => {
              const disabled = (value === "system" || value === "both") && !systemAvailable
              return { value, label: sourceLabel(value), disabled, reason: disabled ? unavailableReason : undefined }
            })}
          />
        </div>

        {shownSource !== "system" && devices.length > 0 && (
          <Select
            value={deviceSelectValue(shownDevice, devices)}
            onValueChange={(v) => void handleDeviceChange(v)}
          >
            <SelectTrigger className="h-8 w-48" aria-label={t("statusRow.microphone")}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={DEFAULT_DEVICE_VALUE}>{t("statusRow.defaultMic")}</SelectItem>
              {devices.map((d) => (
                <SelectItem key={d.ID} value={d.ID}>
                  {d.Name}
                  {d.IsDefault ? t("statusRow.defaultSuffix") : ""}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
      </div>

      {levels?.engine?.state === "behind" && (
        <p className="text-sm text-muted-foreground">{t("statusRow.behindDesc")}</p>
      )}

      {engineErrorText && (
        <div className="flex flex-wrap items-center justify-between gap-3">
          <p id="live-engine-error" className="min-w-0 break-words text-sm text-destructive">
            {engineErrorText}
          </p>
          {onOpenTranscriptionSettings && (
            <Button size="sm" variant="outline" onClick={onOpenTranscriptionSettings}>
              {t("statusRow.openSettings")}
            </Button>
          )}
        </div>
      )}

      <StatusMessage tone={switchError ? "error" : "muted"} className="break-words">
        {switchError ?? (pending ? t("statusRow.switching") : null)}
      </StatusMessage>

      <div className="flex flex-wrap items-center gap-4">
        {source !== "system" && <LevelMeter label={sourceShortLabel("mic")} levels={levels?.mic} noSignal={micNoSignal} />}
        {source !== "mic" && <LevelMeter label={sourceShortLabel("system")} levels={levels?.system} noSignal={sysNoSignal} />}
      </div>

      <StatusMessage tone="muted" className="text-xs">
        {source !== "mic" && levels?.system?.no_signal ? t("statusRow.systemAudioPermissionHint") : null}
      </StatusMessage>

      <StatusMessage tone="warning" className="flex items-center gap-1.5 text-xs font-medium">
        {dropsWarning && (
          <>
            <AlertTriangle aria-hidden="true" className="size-3.5 shrink-0" />
            {t("statusRow.dropsWarning")}
          </>
        )}
      </StatusMessage>
    </div>
  )
}
