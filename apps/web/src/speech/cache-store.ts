import { useEffect, useMemo, useState } from "react";
import {
  api,
  type SpeechCacheDocumentSummary,
  type SpeechCacheLibrarySummary,
} from "@neoread/api";
import { subscribeSpeechConfig } from "./config-store";

type Snapshot = {
  summary?: SpeechCacheLibrarySummary;
  loading: boolean;
  error: string;
};

let state: Snapshot = { loading: false, error: "" };
let requestSeq = 0;
let activeController: AbortController | null = null;
let loadedOnce = false;
const listeners = new Set<() => void>();
let unsubscribeConfig: (() => void) | null = null;

function emit() {
  for (const listener of listeners) listener();
}

export function resetSpeechCacheStoreForTest() {
  activeController?.abort();
  activeController = null;
  requestSeq++;
  loadedOnce = false;
  state = { loading: false, error: "" };
  emit();
}

export function refreshSpeechCacheSummary() {
  if (typeof api.speechCacheSummary !== "function") return Promise.resolve();
  activeController?.abort();
  const controller = new AbortController();
  activeController = controller;
  const seq = ++requestSeq;
  state = { ...state, loading: true, error: "" };
  emit();
  return api
    .speechCacheSummary(controller.signal)
    .then((summary) => {
      if (controller.signal.aborted || seq !== requestSeq) return;
      loadedOnce = true;
      state = { summary, loading: false, error: "" };
      emit();
    })
    .catch((cause) => {
      if (controller.signal.aborted || seq !== requestSeq) return;
      state = {
        ...state,
        loading: false,
        error: cause instanceof Error ? cause.message : "无法读取本地语音缓存",
      };
      emit();
    });
}

export function notifySpeechCacheChanged() {
  if (listeners.size === 0) {
    loadedOnce = false;
    return;
  }
  void refreshSpeechCacheSummary();
}

function ensureConfigSubscription() {
  if (unsubscribeConfig) return;
  unsubscribeConfig = subscribeSpeechConfig({
    onSaveStart: () => {},
    onSaveDone: (_pending, outcome) => {
      if (outcome.state === "saved" || outcome.state === "changed") {
        notifySpeechCacheChanged();
      }
    },
    onConfigSynced: () => {
      notifySpeechCacheChanged();
    },
  });
}

export function useSpeechCacheSummary(enabled = true) {
  const [snapshot, setSnapshot] = useState<Snapshot>(state);

  useEffect(() => {
    if (!enabled || typeof api.speechCacheSummary !== "function") return;
    ensureConfigSubscription();
    const onChange = () => setSnapshot(state);
    listeners.add(onChange);
    setSnapshot(state);
    if (!loadedOnce && !state.loading) {
      void refreshSpeechCacheSummary();
    }
    return () => {
      listeners.delete(onChange);
      if (listeners.size === 0 && unsubscribeConfig) {
        unsubscribeConfig();
        unsubscribeConfig = null;
      }
    };
  }, [enabled]);

  const byDocumentId = useMemo(() => {
    const map = new Map<string, SpeechCacheDocumentSummary>();
    for (const item of snapshot.summary?.documents ?? []) {
      map.set(item.documentId, item);
    }
    return map;
  }, [snapshot.summary]);

  return {
    summary: snapshot.summary,
    byDocumentId,
    loading: snapshot.loading,
    error: snapshot.error,
    refresh: refreshSpeechCacheSummary,
  };
}
