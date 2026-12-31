import { useState } from "react"
import { useTranslation } from "react-i18next"

import { Disclosure } from "@/components/Disclosure"
import { descId, SettingRow } from "@/components/settings/pieces"
import { StatusMessage } from "@/components/StatusMessage"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Progress } from "@/components/ui/progress"
import { Skeleton } from "@/components/ui/skeleton"
import { activeLocale } from "@/i18n"
import { removeTinyASRModel, type AppConfig, type TinyASRModel } from "@/lib/api"
import { languageLabel } from "@/lib/languages"
import { cancelTinyASRDownload, startTinyASRDownload, useTinyASRDownloads, useTinyASRModels } from "@/lib/tinyasr"

/** "English, Spanish and Italian", in the UI language. */
function languageNames(model: TinyASRModel): string {
  return new Intl.ListFormat(activeLocale(), { type: "conjunction" }).format(model.languages.map(languageLabel))
}

/** Languages this person probably speaks: their meetings', the app's and
 *  the browser's, plus English. */
function likelyLanguages(config: AppConfig): Set<string> {
  return new Set([config.lang, activeLocale(), ...navigator.languages, "en"].map((l) => l.toLowerCase().split("-")[0]))
}

/**
 * The languages TinyASR can transcribe, to download or remove. The
 * downloaded and likely ones come first; the rest are folded away.
 */
export function TinyASRModels({ config }: { config: AppConfig }) {
  const { t } = useTranslation()
  const { data, error, refresh } = useTinyASRModels()
  // Decided once, so a row doesn't jump when its download finishes.
  const [first, setFirst] = useState<ReadonlySet<string> | null>(null)
  if (data && !first) {
    const likely = likelyLanguages(config)
    // English is in two models; the first is enough to suggest.
    const covered = new Set<string>()
    setFirst(
      new Set(
        data.models
          .filter((m) => {
            const suggest = m.languages.some((l) => likely.has(l) && !covered.has(l))
            m.languages.forEach((l) => covered.add(l))
            return m.installed || suggest
          })
          .map((m) => m.id),
      ),
    )
  }

  // Nothing works before the first download: make that the main button.
  const none = data?.models.every((m) => !m.installed) ?? false
  const row = (m: TinyASRModel) => <ModelRow key={m.id} model={m} primary={none && first?.has(m.id)} onRemoved={refresh} />
  const more = data?.models.filter((m) => first && !first.has(m.id)) ?? []

  return (
    <section aria-labelledby="tinyasr-languages" className="pt-4">
      <h3 id="tinyasr-languages" className="text-sm font-medium">
        {t("settings.transcription.tinyasrTitle")}
      </h3>
      <p className="mt-0.5 text-sm text-muted-foreground">{t("settings.transcription.tinyasrDesc")}</p>
      {data && !data.supported ? (
        <StatusMessage tone="warning" className="mt-3">
          {t("setup.status.tinyasrUnsupported")}
        </StatusMessage>
      ) : data ? (
        <>
          {data.models.filter((m) => first?.has(m.id)).map(row)}
          {more.length > 0 && (
            <Disclosure label={t("settings.transcription.tinyasrMore")} className="py-2">
              {more.map(row)}
            </Disclosure>
          )}
        </>
      ) : error ? (
        <div className="mt-3 flex flex-wrap items-center gap-3">
          <StatusMessage tone="error" className="min-w-0 flex-1 break-words">
            {t("settings.transcription.tinyasrLoadError", { error })}
          </StatusMessage>
          <Button size="sm" variant="outline" onClick={() => void refresh()}>
            {t("common.tryAgain")}
          </Button>
        </div>
      ) : (
        <div aria-busy="true" className="mt-3 grid gap-3">
          <span className="sr-only">{t("settings.transcription.tinyasrLoading")}</span>
          <Skeleton className="h-12 w-full rounded-lg" />
          <Skeleton className="h-12 w-full rounded-lg" />
        </div>
      )}
    </section>
  )
}

function ModelRow({
  model,
  primary,
  onRemoved,
}: {
  model: TinyASRModel
  primary?: boolean
  onRemoved: () => Promise<void>
}) {
  const { t } = useTranslation()
  const download = useTinyASRDownloads()[model.id]
  const [removing, setRemoving] = useState(false)
  const [removeError, setRemoveError] = useState<string | null>(null)
  const id = `tinyasr-${model.id}`
  const names = languageNames(model)
  const percent = download?.percent ?? null

  const remove = async () => {
    setRemoving(true)
    setRemoveError(null)
    try {
      await removeTinyASRModel(model.id)
      await onRemoved()
    } catch (err) {
      setRemoveError((err instanceof Error ? err.message : String(err)).replace(/\.$/, ""))
    } finally {
      setRemoving(false)
    }
  }

  const error = download?.error
    ? t("settings.transcription.tinyasrError", { error: download.error })
    : removeError && t("settings.transcription.tinyasrRemoveError", { error: removeError })

  return (
    <SettingRow
      label={names}
      id={id}
      description={t("settings.transcription.tinyasrSize", { size: Math.round(model.size / 1e6) })}
      control={
        <div className="grid justify-items-end gap-2">
          {percent !== null ? (
            <div className="flex items-center gap-3">
              <Progress
                value={percent}
                className="w-32"
                aria-label={t("settings.translation.downloadProgressAria", { model: names })}
              />
              <span className="w-9 text-right text-xs text-muted-foreground tabular-nums">{percent}%</span>
              <Button size="sm" variant="outline" onClick={() => cancelTinyASRDownload(model.id)} aria-describedby={descId(id)}>
                {t("common.cancel")}
                <span className="sr-only"> {names}</span>
              </Button>
            </div>
          ) : model.installed ? (
            <div className="flex items-center gap-3">
              <Badge variant="secondary" className="border-transparent bg-primary/15 text-primary">
                {t("settings.translation.downloaded")}
              </Badge>
              <Button size="sm" variant="ghost" disabled={removing} onClick={() => void remove()}>
                {t("settings.transcription.tinyasrRemove")}
                <span className="sr-only"> {names}</span>
              </Button>
            </div>
          ) : (
            <Button
              size="sm"
              variant={primary ? "default" : "outline"}
              onClick={() => void startTinyASRDownload(model.id)}
              aria-describedby={descId(id)}
            >
              {t("settings.transcription.tinyasrDownload")}
              <span className="sr-only"> {names}</span>
            </Button>
          )}
          <StatusMessage tone="error" className="max-w-72 text-xs break-words">
            {error}
          </StatusMessage>
        </div>
      }
    />
  )
}
