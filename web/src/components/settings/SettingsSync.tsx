import { useCallback, useEffect, useRef, useState, type FormEvent, type ReactNode } from "react"
import { useTranslation } from "react-i18next"
import { CircleCheck, Loader2, TriangleAlert } from "lucide-react"

import { StatusMessage } from "@/components/StatusMessage"
import { SettingsSection } from "@/components/settings/pieces"
import { Button } from "@/components/ui/button"
import { Checkbox } from "@/components/ui/checkbox"
import { Input } from "@/components/ui/input"
import { Label } from "@/components/ui/label"
import { Progress } from "@/components/ui/progress"
import { Skeleton } from "@/components/ui/skeleton"
import {
  ApiError,
  cancelPairing,
  getPairStatus,
  hostPairing,
  joinPairing,
  type PairError,
  type PairStatus,
} from "@/lib/api"
import { formatBytes } from "@/lib/format"
import { noAutofill } from "@/lib/inputProps"
import { formatRoute } from "@/lib/route"

const POLL_MS = 700

const ERROR_KEYS = {
  bad_code: "settings.sync.errors.badCode",
  no_host: "settings.sync.errors.noHost",
  code_in_use: "settings.sync.errors.codeInUse",
  wrong_code: "settings.sync.errors.wrongCode",
  expired: "settings.sync.errors.expired",
  rate_limited: "settings.sync.errors.rateLimited",
  offline: "settings.sync.errors.offline",
  unavailable: "settings.sync.errors.unavailable",
  peer_left: "settings.sync.errors.peerLeft",
  peer_canceled: "settings.sync.errors.peerCanceled",
  peer_no_space: "settings.sync.errors.peerNoSpace",
  no_space: "settings.sync.errors.noSpace",
  version: "settings.sync.errors.version",
  limit: "settings.sync.errors.limit",
  failed: "settings.sync.errors.failed",
} as const satisfies Record<PairError, string>

const isRunning = (s: PairStatus | null) =>
  s?.state === "waiting" || s?.state === "connecting" || s?.state === "syncing"

/** Seconds as m:ss. */
const clock = (s: number) => `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`

/** Settings → Sync: pair with another computer by a one-time code and
 *  copy everything both ways. */
export function SettingsSync() {
  const { t } = useTranslation()
  const [status, setStatus] = useState<PairStatus | null>(null)
  const [loadError, setLoadError] = useState<string | null>(null)
  const [actionError, setActionError] = useState<string | null>(null)
  const [codeError, setCodeError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [recordings, setRecordings] = useState(true)
  const [code, setCode] = useState("")
  const codeRef = useRef<HTMLInputElement>(null)

  const refresh = useCallback(
    () =>
      getPairStatus().then(
        (s) => {
          setStatus(s)
          setLoadError(null)
          // Kept after an error, so a typo can be fixed.
          if (s.state === "done") setCode("")
        },
        (err: unknown) => setLoadError(err instanceof Error ? err.message : String(err)),
      ),
    [],
  )

  useEffect(() => {
    void refresh()
  }, [refresh])

  const running = isRunning(status)
  useEffect(() => {
    if (!running) return
    const id = setInterval(() => void refresh(), POLL_MS)
    return () => clearInterval(id)
  }, [running, refresh])

  async function act(action: () => Promise<unknown>) {
    setBusy(true)
    setActionError(null)
    setCodeError(null)
    try {
      await action()
    } catch (err) {
      if (err instanceof ApiError && err.code === "bad_code") {
        setCodeError(t(ERROR_KEYS.bad_code))
        codeRef.current?.focus()
      } else {
        setActionError(err instanceof Error ? err.message : String(err))
      }
    }
    await refresh()
    setBusy(false)
  }

  function join(e: FormEvent) {
    e.preventDefault()
    void act(() => joinPairing(code))
  }

  const cancel = (
    <Button variant="outline" disabled={busy} onClick={() => void act(cancelPairing)}>
      {t("common.cancel")}
    </Button>
  )

  let body
  if (!status) {
    body = loadError ? (
      <div className="flex flex-wrap items-center gap-3">
        <StatusMessage tone="error">{loadError}</StatusMessage>
        <Button size="sm" variant="outline" onClick={() => void refresh()}>
          {t("common.tryAgain")}
        </Button>
      </div>
    ) : (
      <div aria-busy="true" className="grid gap-3 sm:grid-cols-2">
        <Skeleton className="h-40" />
        <Skeleton className="h-40" />
      </div>
    )
  } else if (status.state === "waiting" && status.code) {
    body = <Waiting code={status.code} expiresAt={status.expires_at} cancel={cancel} />
  } else if (status.state === "syncing") {
    body = <Syncing status={status} cancel={cancel} />
  } else if (running) {
    body = (
      <div className="flex flex-wrap items-center gap-3 rounded-lg border border-border p-3">
        <p className="flex min-w-0 flex-1 items-center gap-2 text-sm font-medium">
          <Loader2 aria-hidden="true" className="size-4 motion-safe:animate-spin" />
          {t("settings.sync.connecting")}
        </p>
        {cancel}
      </div>
    )
  } else {
    body = (
      <div className="grid gap-3">
        {status.state === "done" && <Done status={status} />}
        {status.state === "error" && status.error && (
          <p role="alert" className="flex items-start gap-2 rounded-lg border border-border p-3 text-sm font-medium text-warning">
            <TriangleAlert aria-hidden="true" className="mt-0.5 size-4 shrink-0" />
            {t(status.host && status.error === "wrong_code" ? "settings.sync.errors.wrongCodeHost" : ERROR_KEYS[status.error])}
          </p>
        )}
        <div className="grid gap-3 sm:grid-cols-2">
          <div className="grid content-between gap-4 rounded-lg border border-border p-3">
            <div>
              <h3 className="text-sm font-medium">{t("settings.sync.hostTitle")}</h3>
              <p className="mt-1 text-sm text-muted-foreground">{t("settings.sync.hostDesc")}</p>
              <div className="mt-3 flex items-start gap-2">
                <Checkbox
                  id="sync-recordings"
                  className="mt-0.5"
                  checked={recordings}
                  onCheckedChange={(c) => setRecordings(c === true)}
                  aria-describedby="sync-recordings-desc"
                />
                <div className="grid gap-0.5">
                  <label htmlFor="sync-recordings" className="cursor-pointer text-sm font-medium">
                    {t("settings.sync.recordings")}
                  </label>
                  <p id="sync-recordings-desc" className="text-sm text-muted-foreground">
                    {t("settings.sync.recordingsDesc")}
                  </p>
                </div>
              </div>
            </div>
            <Button className="justify-self-start" disabled={busy} onClick={() => void act(() => hostPairing(recordings))}>
              {t("settings.sync.showCode")}
            </Button>
          </div>
          <form noValidate onSubmit={join} className="grid content-between gap-4 rounded-lg border border-border p-3">
            <div>
              <h3 className="text-sm font-medium">{t("settings.sync.joinTitle")}</h3>
              <p id="sync-code-desc" className="mt-1 text-sm text-muted-foreground">
                {t("settings.sync.joinDesc")}
              </p>
              <Label htmlFor="sync-code" className="sr-only">
                {t("settings.sync.codeLabel")}
              </Label>
              <Input
                {...noAutofill}
                id="sync-code"
                ref={codeRef}
                className="mt-3 font-mono tracking-widest uppercase placeholder:tracking-widest"
                autoCapitalize="characters"
                spellCheck={false}
                maxLength={16}
                placeholder="••••-••••"
                value={code}
                onChange={(e) => {
                  setCode(e.target.value)
                  setCodeError(null)
                }}
                aria-invalid={codeError ? true : undefined}
                aria-describedby="sync-code-desc sync-code-error"
              />
              <StatusMessage id="sync-code-error" tone="error" className="mt-1">
                {codeError}
              </StatusMessage>
            </div>
            <Button type="submit" variant="outline" className="justify-self-start" disabled={busy || !code.trim()}>
              {t("settings.sync.connect")}
            </Button>
          </form>
        </div>
      </div>
    )
  }

  return (
    <div>
      <SettingsSection title={t("settings.sync.title")} description={t("settings.sync.desc")}>
        <div className="mt-4">
          {body}
          <StatusMessage tone="error" className="mt-3">
            {actionError}
          </StatusMessage>
        </div>
      </SettingsSection>
      <SettingsSection title={t("settings.sync.howTitle")}>
        <ul className="mt-2 grid list-disc gap-1.5 pl-5 text-sm text-muted-foreground">
          <li>{t("settings.sync.howPrivate")}</li>
          <li>{t("settings.sync.howMerge")}</li>
          <li>{t("settings.sync.howDeleted")}</li>
          <li>{t("settings.sync.howSettings")}</li>
        </ul>
      </SettingsSection>
    </div>
  )
}

function Waiting({ code, expiresAt, cancel }: { code: string; expiresAt?: string; cancel: ReactNode }) {
  const { t } = useTranslation()
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(id)
  }, [])
  const left = expiresAt ? Math.max(0, Math.round((Date.parse(expiresAt) - now) / 1000)) : 0
  return (
    <div className="grid justify-items-center gap-4 rounded-xl border border-border bg-card px-4 py-8 text-center">
      <p className="text-sm font-medium">{t("settings.sync.typeCode")}</p>
      <p className="sr-only" role="status">
        {t("settings.sync.codeAria", { code: [...code.replace("-", "")].join(" ") })}
      </p>
      <p aria-hidden="true" translate="no" className="font-mono text-4xl font-semibold tracking-widest select-all">
        {code}
      </p>
      <p className="text-sm text-muted-foreground tabular-nums">{t("settings.sync.expiresIn", { time: clock(left) })}</p>
      {cancel}
    </div>
  )
}

function Syncing({ status, cancel }: { status: PairStatus; cancel: ReactNode }) {
  const { t } = useTranslation()
  const title = t("settings.sync.syncingWith", { name: status.peer_name ?? "" })
  const percent = status.total_bytes > 0 ? Math.floor((status.done_bytes / status.total_bytes) * 100) : 100
  return (
    <div className="grid gap-3 rounded-lg border border-border p-3">
      <p role="status" className="text-sm font-medium break-words">
        {title}
      </p>
      <Progress value={percent} aria-label={title} />
      <div className="flex flex-wrap items-center gap-3">
        <p className="min-w-0 flex-1 text-sm text-muted-foreground tabular-nums">
          {t("settings.sync.progress", { done: formatBytes(status.done_bytes), total: formatBytes(status.total_bytes) })}{" "}
          {t("settings.sync.keepOpen")}
        </p>
        {cancel}
      </div>
    </div>
  )
}

function Done({ status }: { status: PairStatus }) {
  const { t } = useTranslation()
  const conflicted = status.conflicted ?? []
  return (
    <div role="status" className="grid gap-2 rounded-lg border border-border p-3 text-sm">
      <p className="flex items-center gap-2 font-medium break-words">
        <CircleCheck aria-hidden="true" className="size-4 shrink-0 text-primary" />
        {t("settings.sync.doneWith", { name: status.peer_name ?? "" })}
      </p>
      <p className="text-muted-foreground">
        {status.sent + status.received === 0
          ? t("settings.sync.upToDate")
          : `${t("settings.sync.received", { count: status.received })} · ${t("settings.sync.sent", { count: status.sent })}`}
      </p>
      {conflicted.length > 0 && (
        <div className="grid gap-1">
          <p>{t("settings.sync.conflicts", { count: conflicted.length })}</p>
          <ul className="grid list-disc gap-1 pl-5">
            {conflicted.map((m) => (
              <li key={m.id}>
                <a
                  href={formatRoute({ name: "meeting", id: m.id, tab: "overview" })}
                  className="underline-offset-2 hover:text-foreground hover:underline"
                >
                  {m.title}
                </a>
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  )
}
