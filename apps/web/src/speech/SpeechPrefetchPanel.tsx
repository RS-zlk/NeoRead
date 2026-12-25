import { useEffect, useLayoutEffect, useRef, useState } from "react";
import {
  CheckCircle2,
  Download,
  LoaderCircle,
  Settings2,
  Square,
  Trash2,
} from "lucide-react";
import {
  api,
  type SpeechCacheCheckResult,
  type SpeechConfig,
  type SpeechPrefetchScope,
  type SpeechPrefetchStatus,
  type SpeechUpdate,
} from "@neoread/api";
import type { Document, ReaderAdapter } from "@neoread/core";
import { Button } from "@neoread/ui/components/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@neoread/ui/components/dialog";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@neoread/ui/components/select";
import { t } from "../i18n";
import { useReaderStore } from "../store";
import { notifySpeechCacheChanged } from "./cache-store";
import {
  getPendingSpeechSave,
  isSpeechConfigConflict,
  publishSyncedSpeechConfig,
  startSharedSpeechSave,
  subscribeSpeechConfig,
  type ConfigListener,
} from "./config-store";
import {
  estimateSpeechPayloadBytes,
  formatSpeechBytes,
  loadDocumentSpeechTexts,
  maxSpeechPrefetchBytes,
  maxSpeechPrefetchTexts,
  normalizeSpeechPrefetchScope,
  resolveDocumentSpeechReflow,
  type CollectedSpeechTexts,
} from "./prefetch";
import {
  configuredSpeechProfiles,
  isSavedSpeechProfileReady,
  providers,
  type Provider,
  type SavedSpeechProfile,
} from "./providers";
import { SpeechSettings } from "./SpeechSettings";

export function speechPrefetchScopeLabel(scope: SpeechPrefetchScope) {
  switch (scope) {
    case "translation":
      return t("译文（默认）");
    case "source":
      return t("原文");
    case "both":
      return t("原文 + 译文");
  }
}

function voiceSummary(
  config: Pick<
    SpeechConfig,
    "provider" | "model" | "voice" | "recent"
  >,
) {
  const provider = providers[config.provider].name();
  const voiceName = config.recent?.find((item) => item.id === config.voice)?.name;
  const parts = [provider];
  if (config.voice) parts.push(voiceName || config.voice);
  else if (config.model) parts.push(config.model);
  return parts.join(" · ");
}

export function SpeechPrefetchPanel({
  documentId,
  skipMath = true,
  reflow = false,
  pagesTotal,
  scope: scopeProp,
  onScopeChange,
  reader,
  config: externalConfig,
  syncedStatus,
  syncedStatusSeq = 0,
  onOpenSettings,
  onConfigConflict,
  onStatusChange,
  onMutationStart,
  onMutationSettled,
  allowInlineSettings = false,
}: {
  documentId: string;
  skipMath?: boolean;
  reflow?: boolean;
  pagesTotal?: number;
  scope?: SpeechPrefetchScope;
  onScopeChange?: (scope: SpeechPrefetchScope) => void;
  reader?: ReaderAdapter;
  config?: SpeechConfig;
  syncedStatus?: SpeechPrefetchStatus;
  syncedStatusSeq?: number;
  onOpenSettings?: (provider?: Provider) => void;
  onConfigConflict?: () => void;
  onStatusChange?: (status: SpeechPrefetchStatus) => void;
  onMutationStart?: (documentId: string) => void;
  onMutationSettled?: (documentId: string) => void;
  allowInlineSettings?: boolean;
}) {
  const scope = normalizeSpeechPrefetchScope(scopeProp);
  const [loadedConfig, setLoadedConfig] = useState<SpeechConfig>();
  const [configError, setConfigError] = useState("");
  const [editingSettings, setEditingSettings] = useState(false);
  const [savingSettings, setSavingSettings] = useState(
    () => !!getPendingSpeechSave(),
  );
  const [settingsError, setSettingsError] = useState("");

  const [status, setStatus] = useState<SpeechPrefetchStatus>();
  const [collected, setCollected] = useState<CollectedSpeechTexts>();
  const [check, setCheck] = useState<SpeechCacheCheckResult>();
  const [inspecting, setInspecting] = useState(false);
  const [inspectError, setInspectError] = useState("");
  const [busyAction, setBusyAction] = useState<
    "start" | "cancel" | "clear" | undefined
  >();
  const [actionError, setActionError] = useState("");
  const [refreshTick, setRefreshTick] = useState(0);
  const [chosenProvider, setChosenProvider] = useState<Provider | undefined>();
  useEffect(() => {
    setChosenProvider(undefined);
  }, [documentId]);

  const activeConfig = externalConfig ?? loadedConfig;
  const savedProfiles: SavedSpeechProfile[] = activeConfig
    ? configuredSpeechProfiles(activeConfig)
    : [];
  const statusForDoc =
    status?.documentId === documentId
      ? status
      : syncedStatus?.documentId === documentId
        ? syncedStatus
        : undefined;
  const documentProvider =
    statusForDoc?.provider &&
    (statusForDoc.state === "running" || (statusForDoc.cacheFiles ?? 0) > 0) &&
    statusForDoc.provider in providers
      ? (statusForDoc.provider as Provider)
      : undefined;
  const effectiveProvider = chosenProvider ?? documentProvider;
  const selectedProfile =
    (effectiveProvider &&
      savedProfiles.find((item) => item.provider === effectiveProvider)) ||
    savedProfiles[0];
  const selectedProvider = selectedProfile?.provider;
  const providerOverride =
    activeConfig && selectedProvider && selectedProvider !== activeConfig.provider
      ? selectedProvider
      : undefined;
  const onStatusChangeRef = useRef(onStatusChange);
  onStatusChangeRef.current = onStatusChange;
  const onMutationStartRef = useRef(onMutationStart);
  onMutationStartRef.current = onMutationStart;
  const onMutationSettledRef = useRef(onMutationSettled);
  onMutationSettledRef.current = onMutationSettled;
  const onConfigConflictRef = useRef(onConfigConflict);
  onConfigConflictRef.current = onConfigConflict;
  const readerRef = useRef(reader);
  readerRef.current = reader;
  const listenerRef = useRef<ConfigListener | null>(null);
  const statusSeq = useRef(0);
  const checkSeq = useRef(0);
  const documentRef = useRef(documentId);
  documentRef.current = documentId;
  const mountedRef = useRef(true);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  const applyStatus = (next: SpeechPrefetchStatus, seq: number) => {
    if (
      !mountedRef.current ||
      documentRef.current !== next.documentId ||
      seq < statusSeq.current
    )
      return;
    statusSeq.current = seq;
    setStatus(next);
    onStatusChangeRef.current?.(next);
  };

  useEffect(() => {
    if (
      syncedStatusSeq <= 0 ||
      !syncedStatus ||
      syncedStatus.documentId !== documentId
    )
      return;
    statusSeq.current++;
    setStatus(syncedStatus);
  }, [documentId, syncedStatus, syncedStatusSeq]);

  // Subscribe standalone panels (library dialog) to shared speech config saves
  // so inline edits synchronize across open ReadAloud tabs and external edits
  // refresh our draft revision.
  const configHandler = useRef<ConfigListener>({
    onSaveStart: () => {},
    onSaveDone: () => {},
    onConfigSynced: () => {},
  });
  configHandler.current = {
    onSaveStart: () => setSavingSettings(true),
    onSaveDone: (_pending, outcome, isOrigin) => {
      setSavingSettings(false);
      if (isOrigin || externalConfig) return;
      if (outcome.state === "saved" || outcome.state === "changed") {
        setLoadedConfig(outcome.config);
        setSettingsError(
          editingSettings ? t("朗读设置已更新，请确认后重新保存。") : "",
        );
        setRefreshTick((n) => n + 1);
      } else if (outcome.state === "rejected" && outcome.config) {
        setLoadedConfig(outcome.config);
      } else if (outcome.state === "unknown") {
        setLoadedConfig(undefined);
        setEditingSettings(false);
        setConfigError(outcome.message);
      }
    },
    onConfigSynced: (saved, isOrigin) => {
      if (isOrigin || externalConfig || getPendingSpeechSave()) return;
      setLoadedConfig(saved);
      if (editingSettings) {
        setSettingsError(t("朗读设置已更新，请确认后重新保存。"));
      }
      setRefreshTick((n) => n + 1);
    },
  };
  useLayoutEffect(() => {
    if (externalConfig) return;
    const listener: ConfigListener = {
      onSaveStart: (pending, isOrigin) =>
        configHandler.current.onSaveStart(pending, isOrigin),
      onSaveDone: (pending, outcome, isOrigin) =>
        configHandler.current.onSaveDone(pending, outcome, isOrigin),
      onConfigSynced: (saved, isOrigin) =>
        configHandler.current.onConfigSynced(saved, isOrigin),
    };
    listenerRef.current = listener;
    const unsubscribe = subscribeSpeechConfig(listener);
    setSavingSettings(!!getPendingSpeechSave());
    return () => {
      unsubscribe();
      listenerRef.current = null;
    };
  }, [externalConfig]);

  // Load speech config when rendered standalone (e.g., from library dialog).
  useEffect(() => {
    if (externalConfig) return;
    let canceled = false;
    setConfigError("");
    const pending = getPendingSpeechSave();
    const load = pending
      ? pending.result.then((outcome) =>
          "config" in outcome && outcome.config
            ? outcome.config
            : api.speechConfig(),
        )
      : api.speechConfig();
    void load
      .then((saved) => {
        if (!canceled) setLoadedConfig(saved);
      })
      .catch((cause) => {
        if (!canceled)
          setConfigError(
            cause instanceof Error ? cause.message : t("无法读取朗读设置"),
          );
      });
    return () => {
      canceled = true;
    };
  }, [externalConfig]);

  // Read initial prefetch job status and disk cache stats (guarded by statusSeq
  // so a slow initial "idle" response can never overwrite an explicit start).
  useEffect(() => {
    const seq = ++statusSeq.current;
    setStatus(undefined);
    const controller = new AbortController();
    void api
      .speechPrefetchStatus(documentId, controller.signal)
      .then((next) => {
        if (!controller.signal.aborted) applyStatus(next, seq);
      })
      .catch(() => {});
    return () => controller.abort();
  }, [documentId]);

  // Sequential polling while a background prefetch job is running so slow disk
  // stats never abort themselves. Unmounting stops polling without canceling
  // the background job.
  const isRunning = status?.state === "running";
  useEffect(() => {
    if (!isRunning) return;
    let live = true;
    let timer: number | undefined;
    let controller: AbortController | undefined;
    const poll = () => {
      const seq = ++statusSeq.current;
      controller = new AbortController();
      void api
        .speechPrefetchStatus(documentId, controller.signal)
        .then((next) => {
          if (!live || controller?.signal.aborted) return;
          applyStatus(next, seq);
          if (next.state === "running") {
            timer = window.setTimeout(poll, 1000);
          } else {
            notifySpeechCacheChanged();
            setRefreshTick((n) => n + 1);
          }
        })
        .catch(() => {
          if (live && !controller?.signal.aborted) {
            timer = window.setTimeout(poll, 1000);
          }
        });
    };
    timer = window.setTimeout(poll, 1000);
    return () => {
      live = false;
      if (timer !== undefined) window.clearTimeout(timer);
      controller?.abort();
    };
  }, [documentId, isRunning]);

  // Inspect candidate sentences and local cache hits (0 upstream API calls).
  useEffect(() => {
    if (isRunning || editingSettings) return;
    const seq = ++checkSeq.current;
    const baselineStatusSeq = statusSeq.current;
    const controller = new AbortController();
    setInspecting(true);
    setInspectError("");
    setCheck(undefined);
    void (async () => {
      try {
        const nextCollected = await loadDocumentSpeechTexts(
          documentId,
          { scope, skipMath, reflow, pagesTotal },
          readerRef.current,
          controller.signal,
        );
        if (controller.signal.aborted || seq !== checkSeq.current) return;
        setCollected(nextCollected);
        if (
          !activeConfig?.revision ||
          !selectedProfile ||
          !isSavedSpeechProfileReady(selectedProfile) ||
          nextCollected.texts.length === 0 ||
          nextCollected.texts.length > maxSpeechPrefetchTexts
        ) {
          setInspecting(false);
          return;
        }
        if (
          estimateSpeechPayloadBytes(
            activeConfig.revision,
            nextCollected.texts,
            scope,
            providerOverride,
          ) > maxSpeechPrefetchBytes
        ) {
          setInspecting(false);
          return;
        }
        const nextCheck = await api.checkSpeechCache(
          documentId,
          {
            revision: activeConfig.revision,
            ...(providerOverride ? { provider: providerOverride } : {}),
            texts: nextCollected.texts,
          },
          controller.signal,
        );
        if (controller.signal.aborted || seq !== checkSeq.current) return;
        setCheck(nextCheck);
        if (statusSeq.current === baselineStatusSeq) {
          setStatus((prev) =>
            prev && prev.documentId === documentId
              ? {
                  ...prev,
                  cacheFiles: nextCheck.cacheFiles,
                  cacheBytes: nextCheck.cacheBytes,
                  diskBytes: nextCheck.diskBytes,
                  residualFiles: nextCheck.residualFiles,
                }
              : prev,
          );
        }
        setInspecting(false);
      } catch (cause) {
        if (controller.signal.aborted || seq !== checkSeq.current) return;
        if (isSpeechConfigConflict(cause)) {
          if (externalConfig) {
            onConfigConflictRef.current?.();
          } else {
            void api
              .speechConfig()
              .then((fresh) => {
                if (!controller.signal.aborted && mountedRef.current) {
                  setLoadedConfig(fresh);
                  publishSyncedSpeechConfig(
                    fresh,
                    listenerRef.current ?? undefined,
                  );
                }
              })
              .catch(() => {});
          }
        }
        setInspectError(
          cause instanceof Error ? cause.message : t("无法检查语音缓存"),
        );
        setInspecting(false);
      }
    })();
    return () => controller.abort();
  }, [
    documentId,
    scope,
    skipMath,
    reflow,
    pagesTotal,
    activeConfig?.revision,
    selectedProvider,
    isRunning,
    editingSettings,
    refreshTick,
    externalConfig,
  ]);

  const handleSaveInlineSettings = async (
    draft: SpeechUpdate,
    _preview: boolean,
  ) => {
    if (!activeConfig || getPendingSpeechSave() || !listenerRef.current) return;
    setSettingsError("");
    const pending = startSharedSpeechSave(
      activeConfig,
      draft,
      listenerRef.current,
    );
    const result = await pending.result;
    if (!mountedRef.current) return;
    if (result.state === "saved") {
      setLoadedConfig(result.config);
      setEditingSettings(false);
      setActionError("");
      setRefreshTick((n) => n + 1);
      return;
    }
    if (result.state === "changed") {
      setLoadedConfig(result.config);
      setSettingsError(t("朗读设置已更新，请确认后重新保存。"));
      return;
    }
    if (result.state === "rejected") {
      if (result.config) setLoadedConfig(result.config);
      setSettingsError(result.message);
      return;
    }
    if (result.state === "unknown") {
      setLoadedConfig(undefined);
      setEditingSettings(false);
      setConfigError(result.message);
    }
  };

  const handleStart = async () => {
    if (!activeConfig?.revision || !collected?.texts.length || busyAction)
      return;
    const targetDocId = documentId;
    const seq = ++statusSeq.current;
    checkSeq.current++;
    onMutationStartRef.current?.(targetDocId);
    setBusyAction("start");
    setActionError("");
    try {
      const completeDocument =
        (scope === "source" || (collected.untranslatedBlocks ?? 0) === 0) &&
        (scope === "translation" ||
          ((collected.uncoveredPages ?? 0) === 0 &&
            !collected.uncoveredPagesUnknown));
      const started = await api.startSpeechPrefetch(targetDocId, {
        revision: activeConfig.revision,
        scope,
        ...(providerOverride ? { provider: providerOverride } : {}),
        completeDocument,
        texts: collected.texts,
      });
      notifySpeechCacheChanged();
      if (mountedRef.current) {
        applyStatus(started, seq);
        if (started.state !== "running") setRefreshTick((n) => n + 1);
      } else {
        onMutationSettledRef.current?.(targetDocId);
      }
    } catch (cause) {
      if (!mountedRef.current) {
        onMutationSettledRef.current?.(targetDocId);
        return;
      }
      if (isSpeechConfigConflict(cause)) {
        if (externalConfig) onConfigConflictRef.current?.();
        else {
          void api
            .speechConfig()
            .then((fresh) => {
              if (!mountedRef.current) return;
              setLoadedConfig(fresh);
              publishSyncedSpeechConfig(fresh, listenerRef.current ?? undefined);
            })
            .catch(() => {});
        }
      } else {
        const refreshSeq = ++statusSeq.current;
        void api
          .speechPrefetchStatus(targetDocId)
          .then((latest) => applyStatus(latest, refreshSeq))
          .catch(() => {});
      }
      setActionError(
        cause instanceof Error ? cause.message : t("无法开始预下载语音"),
      );
    } finally {
      if (mountedRef.current) setBusyAction(undefined);
    }
  };

  const handleCancel = async () => {
    if (busyAction) return;
    const targetDocId = documentId;
    const seq = ++statusSeq.current;
    onMutationStartRef.current?.(targetDocId);
    setBusyAction("cancel");
    setActionError("");
    try {
      const canceled = await api.cancelSpeechPrefetch(targetDocId);
      notifySpeechCacheChanged();
      if (mountedRef.current) {
        applyStatus(canceled, seq);
        setRefreshTick((n) => n + 1);
      } else {
        onMutationSettledRef.current?.(targetDocId);
      }
    } catch (cause) {
      if (!mountedRef.current) {
        onMutationSettledRef.current?.(targetDocId);
        return;
      }
      setActionError(
        cause instanceof Error ? cause.message : t("无法取消预下载"),
      );
    } finally {
      if (mountedRef.current) setBusyAction(undefined);
    }
  };

  const handleClear = async () => {
    if (busyAction) return;
    const targetDocId = documentId;
    const seq = ++statusSeq.current;
    checkSeq.current++;
    onMutationStartRef.current?.(targetDocId);
    setBusyAction("clear");
    setActionError("");
    try {
      await api.clearSpeechCache(targetDocId);
      notifySpeechCacheChanged();
      if (!mountedRef.current) {
        onMutationSettledRef.current?.(targetDocId);
        return;
      }
      setCheck(undefined);
      const latest = await api.speechPrefetchStatus(targetDocId);
      if (mountedRef.current) {
        applyStatus(latest, seq);
        setRefreshTick((n) => n + 1);
      } else {
        onMutationSettledRef.current?.(targetDocId);
      }
    } catch (cause) {
      if (!mountedRef.current) {
        onMutationSettledRef.current?.(targetDocId);
        return;
      }
      setActionError(
        cause instanceof Error ? cause.message : t("无法清空语音缓存"),
      );
    } finally {
      if (mountedRef.current) setBusyAction(undefined);
    }
  };

  if (configError) {
    return (
      <p role="alert" className="text-xs text-destructive">
        {configError}
      </p>
    );
  }

  if (!activeConfig) {
    return (
      <p role="status" className="text-xs text-muted-foreground">
        {t("加载中…")}
      </p>
    );
  }

  if (editingSettings && allowInlineSettings) {
    return (
      <SpeechSettings
        key={`${activeConfig.revision || "init"}:${selectedProvider ?? activeConfig.provider}`}
        config={activeConfig}
        defaultProvider={selectedProvider}
        playing={false}
        allowPreview={false}
        saving={savingSettings}
        error={settingsError}
        onCancel={() => {
          setSettingsError("");
          setEditingSettings(false);
        }}
        onSave={handleSaveInlineSettings}
      />
    );
  }

  const setupNeeded =
    !selectedProfile || !isSavedSpeechProfileReady(selectedProfile);
  const cacheFiles = isRunning
    ? (status?.cacheFiles ?? check?.cacheFiles ?? 0)
    : (check?.cacheFiles ?? status?.cacheFiles ?? 0);
  const cacheBytes = isRunning
    ? (status?.cacheBytes ?? check?.cacheBytes ?? 0)
    : (check?.cacheBytes ?? status?.cacheBytes ?? 0);
  const diskBytes = isRunning
    ? (status?.diskBytes ?? status?.cacheBytes ?? check?.diskBytes ?? check?.cacheBytes ?? 0)
    : (check?.diskBytes ?? check?.cacheBytes ?? status?.diskBytes ?? status?.cacheBytes ?? 0);
  const residualFiles = isRunning
    ? (status?.residualFiles ?? check?.residualFiles ?? 0)
    : (check?.residualFiles ?? status?.residualFiles ?? 0);
  const totalTexts = collected?.texts.length ?? 0;
  const partialSourceCoverage =
    scope !== "translation" &&
    ((collected?.uncoveredPages ?? 0) > 0 ||
      collected?.uncoveredPagesUnknown === true);
  const tooMany = totalTexts > maxSpeechPrefetchTexts;
  const payloadTooLarge =
    !tooMany &&
    totalTexts > 0 &&
    !!activeConfig.revision &&
    estimateSpeechPayloadBytes(
      activeConfig.revision,
      collected!.texts,
      scope,
      providerOverride,
    ) > maxSpeechPrefetchBytes;
  const checkedTotal = check?.total ?? totalTexts;
  const missingCount = check ? check.missing : totalTexts;
  const cachedInScope = check ? check.cached : 0;
  const missingChars = check ? check.missingChars : (collected?.totalChars ?? 0);
  const allCached =
    !inspecting &&
    !inspectError &&
    !setupNeeded &&
    totalTexts > 0 &&
    !tooMany &&
    !payloadTooLarge &&
    check !== undefined &&
    missingCount === 0;
  const progressPct =
    status && status.total > 0
      ? Math.min(100, Math.round((status.completed / status.total) * 100))
      : 0;
  const cachedPct =
    checkedTotal > 0
      ? Math.min(100, Math.round((cachedInScope / checkedTotal) * 100))
      : 0;
  const runningScope = status?.scope ?? scope;
  const statusMatchesSelection =
    !status ||
    !selectedProfile ||
    ((!status.provider || status.provider === selectedProfile.provider) &&
      (!status.model || status.model === selectedProfile.model) &&
      (!status.voice || status.voice === selectedProfile.voice) &&
      (!status.scope || status.scope === scope));

  return (
    <div className="flex min-w-0 flex-col gap-2.5 text-xs">
      <Select
        value={isRunning ? runningScope : scope}
        disabled={isRunning || !!busyAction}
        onValueChange={(value) => {
          if (!value) return;
          const next = normalizeSpeechPrefetchScope(value);
          onScopeChange?.(next);
        }}
      >
        <SelectTrigger aria-label={t("预下载范围")} className="w-full min-w-0">
          <SelectValue>
            {speechPrefetchScopeLabel(isRunning ? runningScope : scope)}
          </SelectValue>
        </SelectTrigger>
        <SelectContent align="start" alignItemWithTrigger={false}>
          <SelectItem value="translation">{t("译文（默认）")}</SelectItem>
          <SelectItem value="source">{t("原文")}</SelectItem>
          <SelectItem value="both">{t("原文 + 译文")}</SelectItem>
        </SelectContent>
      </Select>

      <div className="flex items-center gap-1.5 text-muted-foreground">
        {savedProfiles.length > 1 && !setupNeeded ? (
          <Select
            value={
              isRunning && status?.provider
                ? status.provider
                : (selectedProvider ?? activeConfig.provider)
            }
            disabled={isRunning || !!busyAction}
            onValueChange={(value) => {
              if (!value) return;
              setChosenProvider(value as Provider);
            }}
          >
            <SelectTrigger
              size="sm"
              aria-label={t("合成来源")}
              className="min-w-0 flex-1 text-xs"
            >
              <SelectValue className="min-w-0">
                <span className="truncate">
                  {isRunning && status?.provider
                    ? [
                        status.provider in providers
                          ? providers[status.provider as Provider].name()
                          : status.provider,
                        status.voice || status.model,
                      ]
                        .filter(Boolean)
                        .join(" · ")
                    : voiceSummary(selectedProfile)}
                </span>
              </SelectValue>
            </SelectTrigger>
            <SelectContent align="start" alignItemWithTrigger={false}>
              {savedProfiles.map((item) => (
                <SelectItem key={item.provider} value={item.provider}>
                  <span className="truncate">{voiceSummary(item)}</span>
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        ) : (
          <span
            className="min-w-0 flex-1 truncate"
            title={
              selectedProfile ? voiceSummary(selectedProfile) : undefined
            }
          >
            {setupNeeded
              ? t("尚未完成朗读服务配置")
              : voiceSummary(selectedProfile)}
          </span>
        )}
        {(onOpenSettings || allowInlineSettings) && (
          <Button
            size="xs"
            variant="ghost"
            className="shrink-0 px-1.5"
            onClick={() => {
              if (onOpenSettings) onOpenSettings(selectedProvider);
              else setEditingSettings(true);
            }}
          >
            <Settings2 className="size-3.5" />
            {t("朗读设置")}
          </Button>
        )}
      </div>

      {isRunning && status ? (
        <div className="space-y-2 rounded-md border border-border/70 bg-muted/25 p-2.5">
          <div className="flex items-center justify-between gap-2">
            <span className="flex items-center gap-1.5 font-medium text-foreground">
              <LoaderCircle className="size-3.5 motion-safe:animate-spin" />
              {t("正在预下载…")}
            </span>
            <span className="font-medium tabular-nums text-foreground">
              {status.completed} / {status.total}
            </span>
          </div>
          <div
            className="h-1.5 w-full overflow-hidden rounded-full bg-muted"
            role="progressbar"
            aria-label={t("预下载进度")}
            aria-valuemin={0}
            aria-valuemax={status.total}
            aria-valuenow={status.completed}
          >
            <div
              className="h-full rounded-full bg-primary transition-[width] duration-200"
              style={{ width: `${progressPct}%` }}
            />
          </div>
          {status.cached > 0 && (
            <div className="flex items-center justify-between text-muted-foreground tabular-nums">
              <span>{t("新合成 {{count}} 句", { count: status.synthesized })}</span>
              <span>{t("复用 {{count}} 句", { count: status.cached })}</span>
            </div>
          )}
        </div>
      ) : (
        <div className="space-y-2 rounded-md border border-border/70 bg-muted/20 p-2.5">
          {setupNeeded ? (
            <p className="text-muted-foreground">
              {t("请先完成朗读服务配置。")}
            </p>
          ) : inspecting ? (
            <p role="status" className="flex items-center gap-1.5 text-muted-foreground">
              <LoaderCircle className="size-3.5 motion-safe:animate-spin" />
              {t("正在检查已缓存语音…")}
            </p>
          ) : inspectError ? (
            <p role="alert" className="text-destructive">
              {inspectError}
            </p>
          ) : tooMany ? (
            <p className="text-muted-foreground">
              {t("本文待预下载句子数（{{count}}）超过单次上限（{{max}}）。", {
                count: totalTexts,
                max: maxSpeechPrefetchTexts,
              })}
            </p>
          ) : payloadTooLarge ? (
            <p className="text-muted-foreground">
              {t("本文待预下载文本总大小超过单次请求上限，请缩小范围或分别下载原文与译文。")}
            </p>
          ) : totalTexts === 0 ? (
            <p className="text-muted-foreground">
              {scope === "translation"
                ? collected?.parsed === false
                  ? t("本文尚未解析或翻译，暂没有可预下载的译文。")
                  : t("暂无已完成的译文，请等待翻译完成或切换为原文。")
                : t("没有找到可朗读的文字，扫描件请先完成 OCR。")}
            </p>
          ) : (
            <div className="space-y-2" data-speech-coverage-bar>
              <div className="flex items-center justify-between gap-2">
                <span className="flex items-center gap-1.5 font-medium text-foreground">
                  {allCached && (
                    <CheckCircle2 className="size-3.5 shrink-0 text-emerald-600 dark:text-emerald-400" />
                  )}
                  {allCached
                    ? partialSourceCoverage
                      ? t("已解析部分已缓存")
                      : t("已全部缓存")
                    : t("缓存进度")}
                </span>
                <span className="font-medium tabular-nums text-foreground">
                  {cachedInScope} / {checkedTotal}
                </span>
              </div>
              <div
                className="h-1.5 w-full overflow-hidden rounded-full bg-muted"
                role="progressbar"
                aria-label={t("缓存进度")}
                aria-valuemin={0}
                aria-valuemax={checkedTotal}
                aria-valuenow={cachedInScope}
              >
                <div
                  className={
                    allCached
                      ? "h-full rounded-full bg-emerald-500 transition-[width] duration-200"
                      : "h-full rounded-full bg-primary transition-[width] duration-200"
                  }
                  style={{ width: `${allCached ? 100 : cachedPct}%` }}
                />
              </div>
              {missingCount > 0 && (
                <div className="flex items-center justify-between text-muted-foreground tabular-nums">
                  <span>{t("待下载 {{count}} 句", { count: missingCount })}</span>
                  <span>{t("约 {{chars}} 字", { chars: missingChars })}</span>
                </div>
              )}
            </div>
          )}
          {!inspecting &&
            scope !== "source" &&
            (collected?.untranslatedBlocks ?? 0) > 0 && (
              <p className="text-muted-foreground">
                {t("另有 {{count}} 段尚未翻译，本次仅包含已完成译文。", {
                  count: collected!.untranslatedBlocks,
                })}
              </p>
            )}
          {!inspecting &&
            scope !== "translation" &&
            (collected?.uncoveredPages ?? 0) > 0 &&
            collected?.uncoveredPagesUnknown && (
              <p className="text-muted-foreground">
                {reflow
                  ? t("至少检测到 {{count}} 页未解析（文档总页数未获取），重排模式需等待页面解析完成后再补充预下载。", {
                      count: collected!.uncoveredPages,
                    })
                  : t("至少检测到 {{count}} 页未解析（文档总页数未获取），在阅读器中预下载可包含全部未解析页原文。", {
                      count: collected!.uncoveredPages,
                    })}
              </p>
            )}
          {!inspecting &&
            scope !== "translation" &&
            (collected?.uncoveredPages ?? 0) > 0 &&
            !collected?.uncoveredPagesUnknown && (
              <p className="text-muted-foreground">
                {reflow
                  ? t("检测到 {{count}} 页未解析，重排模式需等待页面解析完成后再补充预下载。", {
                      count: collected!.uncoveredPages,
                    })
                  : t("检测到 {{count}} 页未解析，在阅读器中预下载可包含未解析页原文。", {
                      count: collected!.uncoveredPages,
                    })}
              </p>
            )}
          {!inspecting &&
            scope !== "translation" &&
            (collected?.uncoveredPages ?? 0) === 0 &&
            collected?.uncoveredPagesUnknown && (
              <p className="text-muted-foreground">
                {reflow
                  ? t("未获取文档总页数，本次仅覆盖已解析页面；其余页面解析完成后可继续预下载。")
                  : t("未获取文档总页数，本次仅覆盖已解析页面；在阅读器中预下载可包含全部页面原文。")}
              </p>
            )}
          {statusMatchesSelection && status?.state === "failed" && status.error && (
            <p role="alert" className="text-destructive">
              {status.error}
            </p>
          )}
          {statusMatchesSelection && status?.state === "canceled" && (
            <p className="text-muted-foreground">
              {t("上次预下载已取消，已完成的句子已保留。")}
            </p>
          )}
        </div>
      )}

      {actionError && (
        <p role="alert" className="text-destructive">
          {actionError}
        </p>
      )}

      <div className="flex flex-col gap-2 border-t border-border/60 pt-2.5">
        <div
          className="flex min-h-4 items-center justify-between gap-2 text-muted-foreground tabular-nums"
          data-speech-cache-summary
        >
          {cacheFiles > 0 ? (
            <span>
              {t("已缓存 {{files}} 句 · {{size}}", {
                files: cacheFiles,
                size: formatSpeechBytes(diskBytes || cacheBytes),
              })}
            </span>
          ) : residualFiles > 0 || diskBytes > 0 ? (
            <span>
              {t("残留缓存 · {{size}}", {
                size: formatSpeechBytes(diskBytes),
              })}
            </span>
          ) : (
            <span>{t("本文暂无本地语音缓存")}</span>
          )}
        </div>

        <div className="grid grid-cols-2 gap-2">
          <Button
            size="sm"
            variant="ghost"
            className="w-full justify-center whitespace-nowrap text-muted-foreground hover:text-destructive"
            disabled={
              isRunning ||
              !!busyAction ||
              (cacheFiles === 0 && residualFiles === 0 && diskBytes === 0)
            }
            onClick={() => void handleClear()}
          >
            <Trash2 className="size-3.5 shrink-0" />
            {cacheFiles === 0 && (residualFiles > 0 || diskBytes > 0)
              ? t("清理残留")
              : t("清空缓存")}
          </Button>
          {isRunning ? (
            <Button
              size="sm"
              variant="outline"
              className="w-full justify-center whitespace-nowrap"
              disabled={busyAction === "cancel"}
              onClick={() => void handleCancel()}
            >
              <Square className="size-3.5 shrink-0" />
              {t("取消预下载")}
            </Button>
          ) : (
            <Button
              size="sm"
              className="w-full justify-center whitespace-nowrap"
              disabled={
                setupNeeded ||
                inspecting ||
                !!inspectError ||
                tooMany ||
                payloadTooLarge ||
                totalTexts === 0 ||
                allCached ||
                !!busyAction
              }
              onClick={() => void handleStart()}
            >
              <Download className="size-3.5 shrink-0" />
              {allCached
                ? partialSourceCoverage
                  ? t("已解析部分已缓存")
                  : t("已全部缓存")
                : cachedInScope > 0
                  ? t("继续预下载")
                  : t("开始预下载")}
            </Button>
          )}
        </div>
      </div>
    </div>
  );
}

export function SpeechPrefetchDialog({
  document: doc,
  pagesTotal,
  onClose,
}: {
  document: Document;
  pagesTotal?: number;
  onClose: () => void;
}) {
  const theme = useReaderStore((s) => s.theme);
  const setTheme = useReaderStore((s) => s.setTheme);
  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-h-[min(85vh,36rem)] overflow-y-auto sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("预下载朗读语音")}</DialogTitle>
          <DialogDescription className="truncate" title={doc.title}>
            {doc.title}
          </DialogDescription>
        </DialogHeader>
        <SpeechPrefetchPanel
          documentId={doc.id}
          skipMath={theme.skipSpeechMath !== false}
          reflow={resolveDocumentSpeechReflow(theme, doc.id)}
          pagesTotal={pagesTotal}
          scope={theme.speechPrefetchScope}
          onScopeChange={(speechPrefetchScope) =>
            setTheme({ speechPrefetchScope })
          }
          allowInlineSettings
        />
      </DialogContent>
    </Dialog>
  );
}
