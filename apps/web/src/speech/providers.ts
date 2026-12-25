import { useEffect, useMemo, useState } from "react";
import {
  api,
  type SpeechConfig,
  type SpeechOption,
  type SpeechUpdate,
} from "@neoread/api";
import { t } from "../i18n";
import { isMac } from "../shortcuts/shortcuts";

export type Provider = SpeechConfig["provider"];
export type Draft = Omit<SpeechUpdate, "model"> & { model?: string };
export const endpoint = (url: string) => url.trim().replace(/\/+$/, "");

export const providers = {
  fish: {
    name: () => "Fish Audio",
    baseUrl: "https://api.fish.audio",
    models: [
      "s3-pro",
      "s3-pro-free",
      "drama-3",
      "s2.1-pro",
      "s2.1-pro-free",
      "s2-pro",
      "s1",
    ],
  },
  openai: {
    name: () => t("OpenAI 兼容"),
    baseUrl: "https://api.openai.com/v1",
    models: ["gpt-4o-mini-tts", "tts-1", "tts-1-hd"],
  },
  elevenlabs: {
    name: () => "ElevenLabs",
    baseUrl: "https://api.elevenlabs.io",
    models: [
      "eleven_multilingual_v2",
      "eleven_v3",
      "eleven_flash_v2_5",
      "eleven_turbo_v2_5",
    ],
  },
  macos: { name: () => t("macOS 系统语音"), baseUrl: "", models: [] },
  windows: { name: () => t("Windows 系统语音"), baseUrl: "", models: [] },
  piper: {
    name: () => t("Piper（本机）"),
    baseUrl: "http://127.0.0.1:5000/synthesize",
    models: [],
  },
  kokoro: {
    name: () => t("Kokoro（本机）"),
    baseUrl: "http://127.0.0.1:8880/v1",
    models: ["kokoro"],
  },
};

export function systemSpeech(provider: Provider) {
  return provider === "macos" || provider === "windows";
}

export function nativeProvider() {
  if (isMac()) return "macos";
  const platform = window.neoreadDesktop?.platform ?? navigator.platform;
  return /^win/i.test(platform) ? "windows" : undefined;
}

export function localSpeech(provider: Provider) {
  return (
    systemSpeech(provider) || provider === "piper" || provider === "kokoro"
  );
}

export function isLoopbackSpeechURL(baseUrl: string) {
  try {
    const host = new URL(baseUrl.trim()).hostname.toLowerCase();
    return host === "127.0.0.1" || host === "localhost" || host === "::1" || host === "[::1]";
  } catch {
    return false;
  }
}

export function requiresKey(provider: Provider, baseUrl: string) {
  return (
    provider === "fish" ||
    provider === "elevenlabs" ||
    /^https:\/\/api\.openai\.com(?::\d+)?(\/|$)/i.test(baseUrl)
  );
}

export function needsSpeechSetup(saved: SpeechConfig) {
  return (
    !saved.revision ||
    (systemSpeech(saved.provider) && saved.provider !== nativeProvider()) ||
    (requiresKey(saved.provider, saved.baseUrl) && !saved.hasKey)
  );
}

export type SavedSpeechProfile = Pick<
  SpeechConfig,
  "provider" | "baseUrl" | "model" | "voice" | "hasKey" | "revision" | "recent"
> & { isActive: boolean };

export function isSavedSpeechProfileReady(
  profile: Pick<
    SpeechConfig,
    "provider" | "baseUrl" | "model" | "voice" | "hasKey" | "revision"
  >,
) {
  if (!profile.revision) return false;
  if (systemSpeech(profile.provider))
    return profile.provider === nativeProvider();
  if (!profile.baseUrl.trim()) return false;
  if (requiresKey(profile.provider, profile.baseUrl) && !profile.hasKey)
    return false;
  if (profile.provider !== "piper" && !profile.model.trim()) return false;
  if (
    (profile.provider === "openai" ||
      profile.provider === "elevenlabs" ||
      profile.provider === "kokoro") &&
    !profile.voice.trim()
  )
    return false;
  return true;
}

export function configuredSpeechProfiles(
  config: SpeechConfig,
): SavedSpeechProfile[] {
  const list: SavedSpeechProfile[] = [];
  const seen = new Set<Provider>();
  const add = (
    item: Pick<
      SpeechConfig,
      "provider" | "baseUrl" | "model" | "voice" | "hasKey" | "revision" | "recent"
    >,
    isActive: boolean,
  ) => {
    if (seen.has(item.provider)) return;
    if (!isActive && !isSavedSpeechProfileReady(item)) return;
    seen.add(item.provider);
    list.push({ ...item, isActive });
  };
  add(config, true);
  for (const profile of Object.values(config.profiles ?? {})) {
    if (profile) add(profile, false);
  }
  return list;
}

export function changesSpeechService(
  current: SpeechConfig,
  next: SpeechUpdate,
) {
  return (
    next.provider !== current.provider ||
    endpoint(next.baseUrl) !== current.baseUrl ||
    next.model.trim() !== current.model
  );
}

export function useSpeechModels(
  draft: Draft,
  hasKey: boolean,
  confirmed: boolean,
) {
  const { provider, revision, key } = draft;
  const baseUrl = endpoint(draft.baseUrl);
  const presets = providers[provider].models;
  const dynamic = presets.length > 0 && provider !== "fish";
  const missingKey =
    dynamic &&
    requiresKey(provider, baseUrl) &&
    !(key === undefined ? hasKey : key.trim());
  const [attempt, setAttempt] = useState(0);
  const query = useMemo(
    () =>
      dynamic && confirmed && baseUrl && !missingKey
        ? { provider, baseUrl, revision, key }
        : null,
    [provider, baseUrl, revision, key, dynamic, confirmed, missingKey, attempt],
  );
  const [result, setResult] = useState<{
    query: typeof query;
    models: SpeechOption[];
  }>();
  useEffect(() => {
    if (!query) return;
    const controller = new AbortController();
    const finish = (models: SpeechOption[]) => {
      if (!controller.signal.aborted) setResult({ query, models });
    };
    void api.speechModels(query, controller.signal).then(
      ({ models }) => finish(models),
      () => finish([]),
    );
    return () => controller.abort();
  }, [query]);
  const live = result?.query === query ? result.models : undefined;
  const options: SpeechOption[] = live?.length
    ? live
    : presets.map((id) => ({ id }));
  const model =
    draft.model ??
    options.find(({ id }) => id === presets[0])?.id ??
    options[0]?.id ??
    "";
  let origin = t("内置预设");
  if (missingKey) origin = t("填好密钥后自动加载模型");
  else if (query && !live) origin = t("加载中…");
  else if (live && !live.length) origin = t("未获取，显示预设");
  else if (live)
    origin = live.some(({ id }) => id === model.trim())
      ? t("服务列表")
      : t("未在本次服务列表中");
  return {
    options,
    model,
    loading: !!query && !live,
    refresh: query ? () => setAttempt((count) => count + 1) : undefined,
    origin,
  };
}

export function useSpeechVoices(
  draft: Draft,
  hasKey: boolean,
  confirmed: boolean,
) {
  const { provider, revision, key } = draft;
  const baseUrl = endpoint(draft.baseUrl);
  const supported = provider === "openai" || provider === "kokoro";
  const missingKey =
    supported &&
    requiresKey(provider, baseUrl) &&
    !(key === undefined ? hasKey : key.trim());
  const [attempt, setAttempt] = useState(0);
  const query = useMemo(
    () =>
      supported &&
      confirmed &&
      baseUrl &&
      !missingKey &&
      typeof api.speechVoices === "function"
        ? { provider, baseUrl, revision, key }
        : null,
    [provider, baseUrl, revision, key, supported, confirmed, missingKey, attempt],
  );
  const [result, setResult] = useState<{
    query: typeof query;
    voices: SpeechOption[];
  }>();
  useEffect(() => {
    if (!query) return;
    const controller = new AbortController();
    const finish = (voices: SpeechOption[]) => {
      if (!controller.signal.aborted) setResult({ query, voices });
    };
    void api.speechVoices(query, controller.signal).then(
      ({ voices }) => finish(voices ?? []),
      () => finish([]),
    );
    return () => controller.abort();
  }, [query]);
  const live = result?.query === query ? result.voices : undefined;
  return {
    voices: live ?? [],
    loading: !!query && !live,
    refresh: query ? () => setAttempt((count) => count + 1) : undefined,
  };
}
