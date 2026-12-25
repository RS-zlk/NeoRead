import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  ChevronDown,
  ChevronRight,
  Headphones,
  LoaderCircle,
  RefreshCw,
  Settings2,
  Trash2,
} from "lucide-react";
import {
  api,
  type SpeechCacheBatchDeleteResult,
  type SpeechCacheDeleteTarget,
  type SpeechCacheDocumentSummary,
  type SpeechCacheEntrySummary,
  type SpeechConfig,
  type SpeechPrefetchScope,
  type SpeechUpdate,
} from "@neoread/api";
import { Badge } from "@neoread/ui/components/badge";
import { Button } from "@neoread/ui/components/button";
import { Checkbox } from "@neoread/ui/components/checkbox";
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
import { Tabs, TabsList, TabsTrigger } from "@neoread/ui/components/tabs";
import { locale, t } from "../i18n";
import { relativeTime } from "../papers/format";
import { useReaderStore } from "../store";
import {
  notifySpeechCacheChanged,
  useSpeechCacheSummary,
} from "./cache-store";
import {
  getPendingSpeechSave,
  getPlayingSpeechDocumentIds,
  startSharedSpeechSave,
  subscribePlayingSpeechDocuments,
  subscribeSpeechConfig,
  type ConfigListener,
} from "./config-store";
import {
  formatSpeechBytes,
  normalizeSpeechPrefetchScope,
} from "./prefetch";
import { providers, type Provider } from "./providers";
import { speechPrefetchScopeLabel } from "./SpeechPrefetchPanel";
import { SpeechSettings } from "./SpeechSettings";

type CacheFilter = "all" | "ready" | "stale";
type CacheSort = "size" | "activity" | "title";
type StaleDays = 90 | 180 | 365;

const DAY_MS = 24 * 60 * 60 * 1000;

function providerName(provider: string) {
  return provider in providers
    ? providers[provider as Provider].name()
    : provider;
}

export function speechScopeShortLabel(scope: SpeechPrefetchScope) {
  switch (scope) {
    case "translation":
      return t("译文");
    case "source":
      return t("原文");
    case "both":
      return t("原文 + 译文");
  }
}

export function formatSpeechReadyTooltip(
  doc: SpeechCacheDocumentSummary,
  activeVoice?: string,
) {
  const scopes = (doc.readyScopes ?? [])
    .map((s) => speechScopeShortLabel(s))
    .join(" / ");
  const matchingEntry =
    doc.entries.find(
      (entry) => entry.matchesActiveConfig && entry.complete && entry.verified,
    ) ?? doc.entries.find((entry) => entry.complete && entry.verified);
  const provider = doc.readyProvider || matchingEntry?.provider || "";
  const voice = doc.readyVoice || matchingEntry?.voice || activeVoice || "";
  const source = [provider ? providerName(provider) : "", voice]
    .filter(Boolean)
    .join(" / ");
  const completed = doc.readyCompletedAt
    ? new Date(doc.readyCompletedAt).toLocaleString(locale())
    : "";
  return [
    t("已预下载，可离线朗读"),
    source ? t("来源：{{source}}", { source }) : "",
    scopes ? t("范围：{{scopes}}", { scopes }) : "",
    completed ? t("完成于：{{time}}", { time: completed }) : "",
  ]
    .filter(Boolean)
    .join(" · ");
}

function isDocumentStale(
  doc: SpeechCacheDocumentSummary,
  days: StaleDays,
  nowMs: number,
) {
  if (!doc.lastActivityAt) return false;
  const parsed = Date.parse(doc.lastActivityAt);
  if (Number.isNaN(parsed)) return false;
  return nowMs - parsed >= days * DAY_MS;
}

type PendingDeleteConfirm = {
  targets: SpeechCacheDeleteTarget[];
  paperCount: number;
  estimatedBytes: number;
  scopeNote: string;
};

export function SpeechCacheManagerDialog({
  open,
  initialTab = "cache",
  onClose,
}: {
  open: boolean;
  initialTab?: "cache" | "settings";
  onClose: () => void;
}) {
  const [tab, setTab] = useState<"cache" | "settings">(initialTab);
  const [filter, setFilter] = useState<CacheFilter>("all");
  const [staleDays, setStaleDays] = useState<StaleDays>(365);
  const [sort, setSort] = useState<CacheSort>("size");
  const [selectedIds, setSelectedIds] = useState<Set<string>>(new Set());
  const [expandedIds, setExpandedIds] = useState<Set<string>>(new Set());
  const [confirming, setConfirming] = useState<PendingDeleteConfirm | null>(
    null,
  );
  const [deleting, setDeleting] = useState(false);
  const [deleteError, setDeleteError] = useState("");
  const [lastResult, setLastResult] =
    useState<SpeechCacheBatchDeleteResult | null>(null);
  const [playingIds, setPlayingIds] = useState<string[]>(() =>
    getPlayingSpeechDocumentIds(),
  );

  // Settings tab state
  const theme = useReaderStore((s) => s.theme);
  const setTheme = useReaderStore((s) => s.setTheme);
  const [speechConfig, setSpeechConfig] = useState<SpeechConfig>();
  const [configError, setConfigError] = useState("");
  const [savingSettings, setSavingSettings] = useState(
    () => !!getPendingSpeechSave(),
  );
  const [settingsError, setSettingsError] = useState("");
  const [settingsSavedNote, setSettingsSavedNote] = useState("");
  const listenerRef = useRef<ConfigListener | null>(null);
  const mountedRef = useRef(true);

  const { summary, loading, error, refresh } = useSpeechCacheSummary(open);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  useEffect(() => {
    if (!open) return;
    setTab(initialTab);
    setConfirming(null);
    setDeleteError("");
    setLastResult(null);
    setSettingsSavedNote("");
    void refresh();
  }, [open, initialTab, refresh]);

  useEffect(() => {
    if (!open) return;
    setPlayingIds(getPlayingSpeechDocumentIds());
    return subscribePlayingSpeechDocuments(() =>
      setPlayingIds(getPlayingSpeechDocumentIds()),
    );
  }, [open]);

  const configHandler = useRef<ConfigListener>({
    onSaveStart: () => {},
    onSaveDone: () => {},
    onConfigSynced: () => {},
  });
  configHandler.current = {
    onSaveStart: () => setSavingSettings(true),
    onSaveDone: (_pending, outcome, isOrigin) => {
      setSavingSettings(false);
      if (isOrigin) return;
      if (outcome.state === "saved" || outcome.state === "changed") {
        setSpeechConfig(outcome.config);
        setSettingsError(t("朗读设置已更新，请确认后重新保存。"));
      } else if (outcome.state === "rejected" && outcome.config) {
        setSpeechConfig(outcome.config);
      } else if (outcome.state === "unknown") {
        setSpeechConfig(undefined);
        setConfigError(outcome.message);
      }
    },
    onConfigSynced: (saved, isOrigin) => {
      if (isOrigin || getPendingSpeechSave()) return;
      setSpeechConfig(saved);
    },
  };
  useLayoutEffect(() => {
    if (!open) return;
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
  }, [open]);

  useEffect(() => {
    if (!open) return;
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
        if (!canceled) setSpeechConfig(saved);
      })
      .catch((cause) => {
        if (!canceled) {
          setConfigError(
            cause instanceof Error ? cause.message : t("无法读取朗读设置"),
          );
        }
      });
    return () => {
      canceled = true;
    };
  }, [open]);

  const playingSet = useMemo(() => new Set(playingIds), [playingIds]);
  const allDocs = summary?.documents ?? [];
  const docTitleById = useMemo(
    () => new Map(allDocs.map((doc) => [doc.documentId, doc.title])),
    [allDocs],
  );
  const nowMs = Date.now();

  const visibleDocs = useMemo(() => {
    const filtered = allDocs.filter((doc) => {
      if (filter === "ready")
        return doc.readyAnyConfig || doc.readyForActiveConfig;
      if (filter === "stale") return isDocumentStale(doc, staleDays, nowMs);
      return true;
    });
    return [...filtered].sort((a, b) => {
      if (sort === "title") return a.title.localeCompare(b.title);
      if (sort === "activity") {
        const ta = a.lastActivityAt ? Date.parse(a.lastActivityAt) : -1;
        const tb = b.lastActivityAt ? Date.parse(b.lastActivityAt) : -1;
        return ta - tb; // Oldest / least recently used first
      }
      return b.diskBytes - a.diskBytes || a.title.localeCompare(b.title);
    });
  }, [allDocs, filter, staleDays, sort, nowMs]);

  const selectableVisible = useMemo(
    () =>
      visibleDocs.filter(
        (doc) => !doc.running && !playingSet.has(doc.documentId),
      ),
    [visibleDocs, playingSet],
  );

  const selectedDocs = useMemo(
    () => allDocs.filter((doc) => selectedIds.has(doc.documentId)),
    [allDocs, selectedIds],
  );

  const selectedBytes = useMemo(
    () => selectedDocs.reduce((sum, doc) => sum + doc.diskBytes, 0),
    [selectedDocs],
  );

  const allVisibleSelected =
    selectableVisible.length > 0 &&
    selectableVisible.every((doc) => selectedIds.has(doc.documentId));

  const staleSelectableIds = useMemo(
    () =>
      allDocs
        .filter(
          (doc) =>
            !doc.running &&
            !playingSet.has(doc.documentId) &&
            isDocumentStale(doc, staleDays, nowMs),
        )
        .map((doc) => doc.documentId),
    [allDocs, playingSet, staleDays, nowMs],
  );

  const toggleSelect = (docId: string) => {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (next.has(docId)) next.delete(docId);
      else next.add(docId);
      return next;
    });
  };

  const toggleExpand = (docId: string) => {
    setExpandedIds((prev) => {
      const next = new Set(prev);
      if (next.has(docId)) next.delete(docId);
      else next.add(docId);
      return next;
    });
  };

  const toggleSelectAllVisible = () => {
    setSelectedIds((prev) => {
      const next = new Set(prev);
      if (allVisibleSelected) {
        for (const doc of selectableVisible) next.delete(doc.documentId);
      } else {
        for (const doc of selectableVisible) next.add(doc.documentId);
      }
      return next;
    });
  };

  const requestBatchDelete = () => {
    if (!selectedDocs.length) return;
    setDeleteError("");
    setLastResult(null);
    setConfirming({
      targets: selectedDocs.map((doc) => ({ documentId: doc.documentId })),
      paperCount: selectedDocs.length,
      estimatedBytes: selectedBytes,
      scopeNote: t("所选论文的全部语音缓存"),
    });
  };

  const requestDocDelete = (doc: SpeechCacheDocumentSummary) => {
    setDeleteError("");
    setLastResult(null);
    setConfirming({
      targets: [{ documentId: doc.documentId }],
      paperCount: 1,
      estimatedBytes: doc.diskBytes,
      scopeNote: t("《{{title}}》的全部语音缓存", { title: doc.title }),
    });
  };

  const requestEntryDelete = (
    doc: SpeechCacheDocumentSummary,
    entry: SpeechCacheEntrySummary,
  ) => {
    setDeleteError("");
    setLastResult(null);
    const voiceLabel = entry.voice || entry.model || providerName(entry.provider);
    setConfirming({
      targets: [
        {
          documentId: doc.documentId,
          configKey: entry.configKey,
          scope: entry.scope,
        },
      ],
      paperCount: 1,
      estimatedBytes: entry.bytes,
      scopeNote: t("《{{title}}》的 {{voice}} · {{scope}} 缓存（其余音色与范围不受影响）", {
        title: doc.title,
        voice: voiceLabel,
        scope: speechScopeShortLabel(entry.scope),
      }),
    });
  };

  const executeConfirmedDelete = async () => {
    if (!confirming || deleting) return;
    setDeleting(true);
    setDeleteError("");
    try {
      const result = await api.deleteSpeechCacheBatch({
        targets: confirming.targets,
        playingDocumentIds: getPlayingSpeechDocumentIds(),
      });
      if (!mountedRef.current) return;
      setLastResult(result);
      setConfirming(null);
      const failedDocIds = new Set(result.failed.map((f) => f.documentId));
      setSelectedIds((prev) => {
        const next = new Set(prev);
        for (const target of confirming.targets) {
          if (!target.configKey && !failedDocIds.has(target.documentId)) {
            next.delete(target.documentId);
          }
        }
        return next;
      });
      notifySpeechCacheChanged();
    } catch (cause) {
      if (mountedRef.current) {
        setDeleteError(
          cause instanceof Error ? cause.message : t("无法删除语音缓存"),
        );
      }
    } finally {
      if (mountedRef.current) setDeleting(false);
    }
  };

  const handleSaveSettings = async (draft: SpeechUpdate, _preview: boolean) => {
    if (!speechConfig || getPendingSpeechSave() || !listenerRef.current) return;
    setSettingsError("");
    setSettingsSavedNote("");
    const pending = startSharedSpeechSave(
      speechConfig,
      draft,
      listenerRef.current,
    );
    const result = await pending.result;
    if (!mountedRef.current) return;
    if (result.state === "saved") {
      setSpeechConfig(result.config);
      setSettingsSavedNote(t("朗读设置已保存。"));
      notifySpeechCacheChanged();
      return;
    }
    if (result.state === "changed") {
      setSpeechConfig(result.config);
      setSettingsError(t("朗读设置已更新，请确认后重新保存。"));
      return;
    }
    if (result.state === "rejected") {
      if (result.config) setSpeechConfig(result.config);
      setSettingsError(result.message);
      return;
    }
    if (result.state === "unknown") {
      setSpeechConfig(undefined);
      setConfigError(result.message);
    }
  };

  if (!open) return null;

  return (
    <Dialog open onOpenChange={(next) => !next && onClose()}>
      <DialogContent className="flex max-h-[min(86vh,42rem)] flex-col gap-3 overflow-hidden sm:max-w-2xl">
        <DialogHeader className="shrink-0 space-y-2">
          <div className="flex items-center justify-between gap-3 pr-6">
            <DialogTitle className="flex items-center gap-2">
              <Headphones className="size-4 text-muted-foreground" />
              {t("语音缓存与设置")}
            </DialogTitle>
            <Tabs
              value={tab}
              onValueChange={(value) => {
                setConfirming(null);
                setTab(value as "cache" | "settings");
              }}
            >
              <TabsList aria-label={t("语音管理视图")}>
                <TabsTrigger value="cache">{t("已缓存音频")}</TabsTrigger>
                <TabsTrigger value="settings">
                  <Settings2 className="size-3.5" />
                  {t("朗读设置")}
                </TabsTrigger>
              </TabsList>
            </Tabs>
          </div>
          <DialogDescription className="sr-only">
            {t("管理本机语音缓存与朗读设置")}
          </DialogDescription>
        </DialogHeader>

        {tab === "cache" ? (
          <div className="flex min-h-0 flex-1 flex-col gap-3 text-xs">
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-border/70 bg-muted/20 px-3 py-2">
              <div className="flex flex-wrap items-center gap-2 tabular-nums">
                <span className="font-medium text-foreground">
                  {t("共 {{docs}} 篇 · {{files}} 句 · {{size}}", {
                    docs: summary?.totalDocuments ?? 0,
                    files: summary?.totalFiles ?? 0,
                    size: formatSpeechBytes(summary?.totalBytes ?? 0),
                  })}
                </span>
                {summary?.activeVoice && (
                  <span className="text-muted-foreground">
                    {t("当前音色：{{voice}}", { voice: summary.activeVoice })}
                  </span>
                )}
              </div>
              <Button
                size="xs"
                variant="ghost"
                disabled={loading}
                onClick={() => void refresh()}
              >
                <RefreshCw
                  className={
                    loading
                      ? "size-3.5 motion-safe:animate-spin"
                      : "size-3.5"
                  }
                />
                {t("刷新")}
              </Button>
            </div>

            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-1.5">
                <Button
                  size="xs"
                  variant={filter === "all" ? "secondary" : "ghost"}
                  onClick={() => setFilter("all")}
                >
                  {t("全部")}
                </Button>
                <Button
                  size="xs"
                  variant={filter === "ready" ? "secondary" : "ghost"}
                  onClick={() => setFilter("ready")}
                >
                  {t("当前可用")}
                </Button>
                <Button
                  size="xs"
                  variant={filter === "stale" ? "secondary" : "ghost"}
                  onClick={() => setFilter("stale")}
                >
                  {t("久未阅读")}
                </Button>
                <Select
                  value={String(staleDays)}
                  onValueChange={(value) => {
                    if (value === "90" || value === "180" || value === "365") {
                      setStaleDays(Number(value) as StaleDays);
                    }
                  }}
                >
                  <SelectTrigger
                    size="sm"
                    aria-label={t("久未阅读天数")}
                    className="h-7 w-24 text-xs"
                  >
                    <SelectValue>
                      {t("超 {{days}} 天", { days: staleDays })}
                    </SelectValue>
                  </SelectTrigger>
                  <SelectContent align="start" alignItemWithTrigger={false}>
                    <SelectItem value="365">{t("超 365 天（默认）")}</SelectItem>
                    <SelectItem value="180">{t("超 180 天")}</SelectItem>
                    <SelectItem value="90">{t("超 90 天")}</SelectItem>
                  </SelectContent>
                </Select>
                <Button
                  size="xs"
                  variant="outline"
                  disabled={staleSelectableIds.length === 0}
                  title={t("仅勾选上次阅读或播放早于所选天数的论文；时间未知、播放中或下载中不会自动勾选")}
                  onClick={() => {
                    setFilter("stale");
                    setSelectedIds(new Set(staleSelectableIds));
                  }}
                >
                  {t("勾选久未阅读（{{count}}）", {
                    count: staleSelectableIds.length,
                  })}
                </Button>
              </div>

              <Select
                value={sort}
                onValueChange={(value) =>
                  value && setSort(value as CacheSort)
                }
              >
                <SelectTrigger
                  size="sm"
                  aria-label={t("排序方式")}
                  className="h-7 w-28 text-xs"
                >
                  <SelectValue>
                    {sort === "size"
                      ? t("按占用空间")
                      : sort === "activity"
                        ? t("按最近使用")
                        : t("按标题")}
                  </SelectValue>
                </SelectTrigger>
                <SelectContent align="end" alignItemWithTrigger={false}>
                  <SelectItem value="size">{t("按占用空间")}</SelectItem>
                  <SelectItem value="activity">{t("按最近使用")}</SelectItem>
                  <SelectItem value="title">{t("按标题")}</SelectItem>
                </SelectContent>
              </Select>
            </div>

            {confirming && (
              <div
                role="region"
                aria-label={t("确认删除语音缓存")}
                className="space-y-2 rounded-md border border-destructive/40 bg-destructive/5 p-3"
              >
                <p className="font-medium text-foreground">
                  {t("确认删除 {{count}} 篇论文的语音缓存（约释放 {{size}}）？", {
                    count: confirming.paperCount,
                    size: formatSpeechBytes(confirming.estimatedBytes),
                  })}
                </p>
                <p className="text-muted-foreground">
                  {confirming.scopeNote}
                  {" · "}
                  {t("仅删除本地语音缓存，不影响论文原文、译文与批注。")}
                </p>
                <div className="flex justify-end gap-2">
                  <Button
                    size="xs"
                    variant="ghost"
                    disabled={deleting}
                    onClick={() => setConfirming(null)}
                  >
                    {t("取消")}
                  </Button>
                  <Button
                    size="xs"
                    variant="destructive"
                    disabled={deleting}
                    onClick={() => void executeConfirmedDelete()}
                  >
                    {deleting ? (
                      <LoaderCircle className="size-3.5 motion-safe:animate-spin" />
                    ) : (
                      <Trash2 className="size-3.5" />
                    )}
                    {t("确认删除")}
                  </Button>
                </div>
              </div>
            )}

            {deleteError && (
              <p role="alert" className="text-destructive">
                {deleteError}
              </p>
            )}

            {lastResult && (
              <div
                role="status"
                className="space-y-1 rounded-md border border-border/70 bg-muted/20 px-3 py-2"
              >
                <p className="text-foreground tabular-nums">
                  {t("已完成清理：成功 {{deleted}} 项，释放 {{size}}。", {
                    deleted: lastResult.deletedCount,
                    size: formatSpeechBytes(lastResult.removedBytes),
                  })}
                </p>
                {lastResult.failed.length > 0 && (
                  <ul className="space-y-0.5 text-muted-foreground">
                    {lastResult.failed.map((item, idx) => (
                      <li key={`${item.documentId}:${item.configKey ?? ""}:${item.scope ?? ""}:${idx}`}>
                        {(docTitleById.get(item.documentId) ?? item.documentId) +
                          "：" +
                          item.message}
                      </li>
                    ))}
                  </ul>
                )}
              </div>
            )}

            <div className="min-h-0 flex-1 overflow-y-auto rounded-md border border-border/70">
              {error ? (
                <p role="alert" className="p-4 text-destructive">
                  {error}
                </p>
              ) : loading && !summary ? (
                <p
                  role="status"
                  className="flex items-center gap-2 p-4 text-muted-foreground"
                >
                  <LoaderCircle className="size-3.5 motion-safe:animate-spin" />
                  {t("正在加载语音缓存列表…")}
                </p>
              ) : visibleDocs.length === 0 ? (
                <p className="p-6 text-center text-muted-foreground">
                  {allDocs.length === 0
                    ? t("当前书库还没有本地语音缓存。")
                    : t("当前筛选条件下没有匹配的语音缓存。")}
                </p>
              ) : (
                <div className="divide-y divide-border/60">
                  {visibleDocs.map((doc) => {
                    const playing = playingSet.has(doc.documentId);
                    const locked = doc.running || playing;
                    const expanded = expandedIds.has(doc.documentId);
                    const checked = selectedIds.has(doc.documentId);
                    const hasEntries = doc.entries.length > 0;
                    const lastUsed = doc.lastActivityAt
                      ? relativeTime(doc.lastActivityAt, nowMs)
                      : t("时间未知");
                    return (
                      <div key={doc.documentId} className="p-2.5">
                        <div className="flex items-start gap-2">
                          <Checkbox
                            checked={checked}
                            disabled={locked}
                            aria-label={t("选择 {{title}}", {
                              title: doc.title,
                            })}
                            className="mt-0.5"
                            onCheckedChange={() => toggleSelect(doc.documentId)}
                          />
                          {hasEntries ? (
                            <Button
                              size="icon-xs"
                              variant="ghost"
                              className="mt-0.5 shrink-0"
                              aria-label={
                                expanded
                                  ? t("收起 {{title}} 的音色与范围", {
                                      title: doc.title,
                                    })
                                  : t("展开 {{title}} 的音色与范围", {
                                      title: doc.title,
                                    })
                              }
                              aria-expanded={expanded}
                              onClick={() => toggleExpand(doc.documentId)}
                            >
                              {expanded ? (
                                <ChevronDown className="size-3.5" />
                              ) : (
                                <ChevronRight className="size-3.5" />
                              )}
                            </Button>
                          ) : (
                            <span className="w-6 shrink-0" />
                          )}
                          <div className="min-w-0 flex-1 space-y-1">
                            <div className="flex flex-wrap items-center gap-1.5">
                              <span
                                className="truncate font-medium text-foreground"
                                title={doc.title}
                              >
                                {doc.title}
                              </span>
                              {(doc.readyAnyConfig || doc.readyForActiveConfig) && (
                                <Badge variant="secondary">
                                  {doc.readyForActiveConfig
                                    ? t("当前可用")
                                    : [
                                        doc.readyProvider
                                          ? providerName(doc.readyProvider)
                                          : t("已预下载"),
                                        doc.readyVoice,
                                      ]
                                        .filter(Boolean)
                                        .join(" · ")}
                                </Badge>
                              )}
                              {doc.unverified && (
                                <Badge variant="outline">{t("未核验")}</Badge>
                              )}
                              {!doc.readyAnyConfig &&
                                !doc.readyForActiveConfig &&
                                !doc.unverified &&
                                hasEntries && (
                                  <Badge variant="outline">
                                    {t("部分缓存")}
                                  </Badge>
                                )}
                              {doc.running && (
                                <Badge variant="secondary">
                                  {t("下载中")}
                                </Badge>
                              )}
                              {playing && (
                                <Badge variant="secondary">
                                  {t("朗读中")}
                                </Badge>
                              )}
                              {doc.trashed && (
                                <Badge variant="outline">{t("回收站")}</Badge>
                              )}
                            </div>
                            <div className="flex flex-wrap items-center gap-x-3 gap-y-0.5 text-muted-foreground tabular-nums">
                              <span>
                                {t("{{files}} 句 · {{size}}", {
                                  files: doc.cacheFiles,
                                  size: formatSpeechBytes(doc.diskBytes),
                                })}
                              </span>
                              <span>
                                {t("上次使用：{{time}}", { time: lastUsed })}
                              </span>
                              {doc.residualFiles ? (
                                <span>
                                  {t("含 {{count}} 个残留文件", {
                                    count: doc.residualFiles,
                                  })}
                                </span>
                              ) : null}
                            </div>
                          </div>
                          <Button
                            size="icon-xs"
                            variant="ghost"
                            className="shrink-0 text-muted-foreground hover:text-destructive"
                            disabled={locked || deleting}
                            aria-label={t("删除 {{title}} 的语音缓存", {
                              title: doc.title,
                            })}
                            title={
                              locked
                                ? t("正在朗读或预下载中，无法删除")
                                : t("删除本文全部语音缓存")
                            }
                            onClick={() => requestDocDelete(doc)}
                          >
                            <Trash2 className="size-3.5" />
                          </Button>
                        </div>

                        {expanded && hasEntries && (
                          <div className="mt-2 ml-8 space-y-1.5 border-l border-border/70 pl-3">
                            {doc.entries.map((entry) => {
                              const entryKey = `${entry.configKey}:${entry.scope}`;
                              const statusLabel =
                                entry.complete && entry.verified
                                  ? entry.matchesActiveConfig
                                    ? t("当前配置完整")
                                    : t("其他音色完整")
                                  : !entry.verified
                                    ? t("缺少部分音频")
                                    : t("部分范围");
                              return (
                                <div
                                  key={entryKey}
                                  className="flex items-center justify-between gap-2 rounded bg-muted/30 px-2.5 py-1.5"
                                >
                                  <div className="min-w-0 space-y-0.5">
                                    <div className="flex flex-wrap items-center gap-1.5">
                                      <span className="truncate font-medium text-foreground">
                                        {[
                                          providerName(entry.provider),
                                          entry.model,
                                          entry.voice,
                                        ]
                                          .filter(Boolean)
                                          .join(" · ")}
                                      </span>
                                      <Badge variant="outline">
                                        {speechScopeShortLabel(entry.scope)}
                                      </Badge>
                                      <span className="text-muted-foreground">
                                        {statusLabel}
                                      </span>
                                    </div>
                                    <div className="text-muted-foreground tabular-nums">
                                      {t("{{present}}/{{total}} 句 · {{size}}", {
                                        present: entry.presentFiles,
                                        total: entry.sentenceCount,
                                        size: formatSpeechBytes(entry.bytes),
                                      })}
                                      {entry.completedAt
                                        ? ` · ${new Date(
                                            entry.completedAt,
                                          ).toLocaleString(locale())}`
                                        : ""}
                                    </div>
                                  </div>
                                  <Button
                                    size="xs"
                                    variant="ghost"
                                    className="shrink-0 text-muted-foreground hover:text-destructive"
                                    disabled={locked || deleting}
                                    onClick={() =>
                                      requestEntryDelete(doc, entry)
                                    }
                                  >
                                    <Trash2 className="size-3" />
                                    {t("删除此范围")}
                                  </Button>
                                </div>
                              );
                            })}
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              )}
            </div>

            <div className="flex shrink-0 items-center justify-between gap-3 border-t border-border/60 pt-2.5">
              <label className="flex cursor-pointer items-center gap-2 text-muted-foreground">
                <Checkbox
                  checked={allVisibleSelected}
                  disabled={selectableVisible.length === 0}
                  aria-label={t("全选当前列表")}
                  onCheckedChange={toggleSelectAllVisible}
                />
                <span className="tabular-nums">
                  {selectedDocs.length > 0
                    ? t("已选 {{count}} 篇（约 {{size}}）", {
                        count: selectedDocs.length,
                        size: formatSpeechBytes(selectedBytes),
                      })
                    : t("全选当前列表")}
                </span>
              </label>
              <Button
                size="sm"
                variant="destructive"
                disabled={selectedDocs.length === 0 || deleting}
                onClick={requestBatchDelete}
              >
                <Trash2 className="size-3.5" />
                {t("删除所选")}
              </Button>
            </div>
          </div>
        ) : (
          <div className="min-h-0 flex-1 space-y-4 overflow-y-auto pr-1 text-xs">
            <div className="flex items-center justify-between gap-4 rounded-md border border-border/70 bg-muted/20 px-3 py-2 text-sm">
              <span id="manager-prefetch-scope-label" className="text-xs font-medium">
                {t("语音预下载默认范围")}
              </span>
              <Select
                value={normalizeSpeechPrefetchScope(theme.speechPrefetchScope)}
                onValueChange={(value) =>
                  value &&
                  setTheme({
                    speechPrefetchScope: normalizeSpeechPrefetchScope(value),
                  })
                }
              >
                <SelectTrigger
                  size="sm"
                  aria-labelledby="manager-prefetch-scope-label"
                  className="w-36 shrink-0"
                >
                  <SelectValue>
                    {speechPrefetchScopeLabel(
                      normalizeSpeechPrefetchScope(theme.speechPrefetchScope),
                    )}
                  </SelectValue>
                </SelectTrigger>
                <SelectContent align="end" alignItemWithTrigger={false}>
                  <SelectItem value="translation">
                    {t("译文（默认）")}
                  </SelectItem>
                  <SelectItem value="source">{t("原文")}</SelectItem>
                  <SelectItem value="both">{t("原文 + 译文")}</SelectItem>
                </SelectContent>
              </Select>
            </div>

            {settingsSavedNote && (
              <p role="status" className="text-emerald-600 dark:text-emerald-400">
                {settingsSavedNote}
              </p>
            )}
            {configError ? (
              <p role="alert" className="text-destructive">
                {configError}
              </p>
            ) : !speechConfig ? (
              <p role="status" className="text-muted-foreground">
                {t("加载中…")}
              </p>
            ) : (
              <SpeechSettings
                key={speechConfig.revision || "init"}
                config={speechConfig}
                playing={false}
                allowPreview={false}
                saving={savingSettings}
                error={settingsError}
                onCancel={onClose}
                onSave={handleSaveSettings}
              />
            )}
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}
