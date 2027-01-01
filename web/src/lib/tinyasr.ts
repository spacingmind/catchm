import { useCallback, useEffect, useState, useSyncExternalStore } from "react"

import { downloadTinyASRModel, getTinyASRModels, type TinyASRModel } from "@/lib/api"

/** A TinyASR model download: running (percent), or how it failed. */
export interface TinyASRDownload {
  percent: number | null
  error: string | null
}

// Downloads live here and not in the settings page, so one goes on (and
// is still shown) when the user looks at another page meanwhile.
let downloads: Readonly<Record<string, TinyASRDownload>> = {}
const controllers = new Map<string, AbortController>()
const listeners = new Set<() => void>()

function setDownload(id: string, d: TinyASRDownload | null) {
  const { [id]: _, ...rest } = downloads
  downloads = d ? { ...rest, [id]: d } : rest
  listeners.forEach((l) => l())
}

export async function startTinyASRDownload(id: string): Promise<void> {
  if (controllers.has(id)) return
  const controller = new AbortController()
  controllers.set(id, controller)
  setDownload(id, { percent: 0, error: null })
  try {
    await downloadTinyASRModel(
      id,
      (done, total) => setDownload(id, { percent: Math.floor((done / total) * 100), error: null }),
      controller.signal,
    )
    setDownload(id, null)
  } catch (err) {
    const message = err instanceof Error ? err.message : String(err)
    setDownload(id, controller.signal.aborted ? null : { percent: null, error: message.replace(/\.$/, "") })
  } finally {
    controllers.delete(id)
  }
}

export function cancelTinyASRDownload(id: string) {
  controllers.get(id)?.abort()
}

function subscribe(onChange: () => void) {
  listeners.add(onChange)
  return () => {
    listeners.delete(onChange)
  }
}

export function useTinyASRDownloads(): Readonly<Record<string, TinyASRDownload>> {
  return useSyncExternalStore(subscribe, () => downloads)
}

/** The model list, read again whenever a download ends. */
export function useTinyASRModels() {
  const [data, setData] = useState<{ supported: boolean; models: TinyASRModel[] } | null>(null)
  const [error, setError] = useState<string | null>(null)
  const refresh = useCallback(
    () =>
      getTinyASRModels()
        .then((d) => {
          setData(d)
          setError(null)
        })
        .catch((err: unknown) => setError((err instanceof Error ? err.message : String(err)).replace(/\.$/, ""))),
    [],
  )
  const running = Object.values(useTinyASRDownloads()).filter((d) => d.percent !== null).length
  useEffect(() => {
    void refresh()
  }, [refresh, running])
  return { data, error, refresh }
}
