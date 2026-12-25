import {
  api,
  reportDiagnostic,
  RequestError,
  type SpeechConfig,
  type SpeechUpdate,
} from "@neoread/api";
import { t } from "../i18n";
import { changesSpeechService } from "./providers";

export type SaveResult =
  | { state: "saved" | "changed"; config: SpeechConfig }
  | { state: "rejected"; message: string; config?: SpeechConfig }
  | { state: "unknown"; message: string };

export type PendingSave = {
  previous: SpeechConfig;
  draft: SpeechUpdate;
  result: Promise<SaveResult>;
};

export type ConfigListener = {
  onSaveStart: (pending: PendingSave, isOrigin: boolean) => void;
  onSaveDone: (
    pending: PendingSave,
    result: SaveResult,
    isOrigin: boolean,
  ) => void;
  onConfigSynced: (saved: SpeechConfig, isOrigin: boolean) => void;
};

let pendingSave: PendingSave | undefined;
let configEpoch = 0;
let latestConfig: SpeechConfig | undefined;
let configUnconfirmed = false;
const configListeners = new Set<ConfigListener>();
const playingDocumentCounts = new Map<string, number>();
const playingListeners = new Set<() => void>();

export function addPlayingSpeechDocument(documentId: string) {
  if (!documentId) return;
  const prev = playingDocumentCounts.get(documentId) ?? 0;
  playingDocumentCounts.set(documentId, prev + 1);
  if (prev === 0) {
    for (const listener of playingListeners) listener();
  }
}

export function removePlayingSpeechDocument(documentId: string) {
  if (!documentId) return;
  const prev = playingDocumentCounts.get(documentId) ?? 0;
  if (prev <= 1) {
    if (playingDocumentCounts.delete(documentId)) {
      for (const listener of playingListeners) listener();
    }
  } else {
    playingDocumentCounts.set(documentId, prev - 1);
  }
}

export function getPlayingSpeechDocumentIds(): string[] {
  return [...playingDocumentCounts.keys()];
}

export function subscribePlayingSpeechDocuments(listener: () => void) {
  playingListeners.add(listener);
  return () => {
    playingListeners.delete(listener);
  };
}

export function isSpeechConfigConflict(cause: unknown): boolean {
  return (
    cause instanceof RequestError &&
    cause.status === 409 &&
    (!cause.code || cause.code === "speech_config_conflict")
  );
}

export function getPendingSpeechSave() {
  return pendingSave;
}

export function getSpeechConfigEpoch() {
  return configEpoch;
}

export function getLatestSpeechConfig() {
  return latestConfig;
}

export function setLatestSpeechConfig(config: SpeechConfig | undefined) {
  latestConfig = config;
}

export function bumpSpeechConfigEpoch() {
  configEpoch++;
}

export function isSpeechConfigUnconfirmed() {
  return configUnconfirmed;
}

export function setSpeechConfigUnconfirmed(value: boolean) {
  configUnconfirmed = value;
}

export function subscribeSpeechConfig(listener: ConfigListener) {
  configListeners.add(listener);
  return () => {
    configListeners.delete(listener);
    if (!configListeners.size && !pendingSave) {
      latestConfig = undefined;
    }
  };
}

function isRemarkOnlyDraft(previous: SpeechConfig, draft: SpeechUpdate) {
  const voice = draft.voice.trim();
  return (
    voice.length > 0 &&
    draft.voiceName !== undefined &&
    !changesSpeechService(previous, draft) &&
    voice === previous.voice &&
    draft.key === undefined
  );
}

async function saveAndVerify(
  previous: SpeechConfig,
  draft: SpeechUpdate,
): Promise<SaveResult> {
  try {
    const config = await api.saveSpeechConfig(draft);
    if (config?.revision) return { state: "saved", config };
  } catch (cause) {
    if (cause instanceof RequestError && cause.status === 400)
      return { state: "rejected", message: cause.message };
  }
  const config = await api.speechConfig().catch(() => undefined);
  if (typeof config?.revision !== "string") {
    reportDiagnostic({ level: "error", event: "speech.config_check_failed" });
    return { state: "unknown", message: t("无法确认朗读设置，请重试。") };
  }
  if (config.revision !== draft.revision) {
    reportDiagnostic({ level: "warn", event: "speech.config_changed" });
    return { state: "changed", config };
  }
  if (isRemarkOnlyDraft(previous, draft)) {
    const voice = draft.voice.trim();
    const expected = draft.voiceName!.trim();
    const item = config.recent?.find((option) => option.id === voice);
    if (item && (item.name ?? "") === expected) {
      return { state: "saved", config };
    }
  }
  reportDiagnostic({ level: "info", event: "speech.config_unchanged" });
  return {
    state: "rejected",
    message: t("未确认保存成功，请检查朗读设置。"),
    config,
  };
}

export function startSharedSpeechSave(
  previous: SpeechConfig,
  draft: SpeechUpdate,
  origin: ConfigListener,
) {
  configEpoch++;
  let entry!: PendingSave;
  const result = saveAndVerify(previous, draft).then((outcome) => {
    if (pendingSave === entry) pendingSave = undefined;
    if (outcome.state === "saved" || outcome.state === "changed") {
      configEpoch++;
      latestConfig = outcome.config;
      if (outcome.state === "saved") configUnconfirmed = false;
    } else if (outcome.state === "rejected" && outcome.config) {
      configEpoch++;
      latestConfig = outcome.config;
    } else if (outcome.state === "unknown") {
      configEpoch++;
      latestConfig = undefined;
      configUnconfirmed = true;
    }
    for (const listener of configListeners) {
      listener.onSaveDone(entry, outcome, listener === origin);
    }
    return outcome;
  });
  entry = { previous, draft, result };
  pendingSave = entry;
  for (const listener of configListeners) {
    listener.onSaveStart(entry, listener === origin);
  }
  return entry;
}

export function publishSyncedSpeechConfig(
  saved: SpeechConfig,
  origin?: ConfigListener,
) {
  if (pendingSave) return;
  configEpoch++;
  latestConfig = saved;
  for (const listener of configListeners) {
    listener.onConfigSynced(saved, listener === origin);
  }
}
