import { useEffect, useRef, useState } from "react";
import {
  Check,
  ChevronDown,
  LoaderCircle,
  RefreshCw,
  Square,
  Volume2,
} from "lucide-react";
import {
  api,
  type SpeechConfig,
  type SpeechOption,
  type SpeechUpdate,
} from "@neoread/api";
import { Button } from "@neoread/ui/components/button";
import { Input } from "@neoread/ui/components/input";
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from "@neoread/ui/components/popover";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@neoread/ui/components/select";
import { t } from "../i18n";
import {
  endpoint,
  localSpeech,
  nativeProvider,
  providers,
  requiresKey,
  systemSpeech,
  useSpeechModels,
  useSpeechVoices,
  type Provider,
  type Draft,
} from "./providers";

function previewSampleText(voiceId: string) {
  const id = voiceId.trim();
  if (
    /^(Ryan|Aiden|Samantha|Daniel|Alex|Karen|Moira|Tessa|alloy|ash|ballad|coral|echo|fable|nova|onyx|sage|shimmer|verse)$/i.test(
      id,
    ) ||
    /^[ab][fm]_/i.test(id)
  ) {
    return "Hello, this is a voice preview.";
  }
  if (/^Ono_Anna$/i.test(id) || /^j[fm]_/i.test(id)) {
    return "こんにちは、音声の試聴です。";
  }
  if (/^Sohee$/i.test(id)) {
    return "안녕하세요, 음성 미리듣기입니다.";
  }
  return t("你好，这是朗读试听。");
}

function SpeechSelect({
  label,
  value,
  options,
  onChange,
}: {
  label: string;
  value?: string;
  options: SpeechOption[];
  onChange: (id: string) => void;
}) {
  const current = options.find((option) => option.id === value);
  return (
    <Select value={value ?? null} onValueChange={(id) => id && onChange(id)}>
      <SelectTrigger
        aria-label={label}
        title={value}
        className={value === undefined ? "shrink-0 text-xs" : "w-full min-w-0"}
      >
        <SelectValue className="min-w-0">
          <span className="truncate">{current?.name || value || label}</span>
        </SelectValue>
      </SelectTrigger>
      <SelectContent
        align="start"
        alignItemWithTrigger={false}
        className="max-h-[min(17rem,var(--available-height))] [-webkit-app-region:no-drag]"
      >
        {options.map(({ id, name }) => (
          <SelectItem key={id} value={id} title={id}>
            <span className="truncate">{name || id}</span>
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}

export function SpeechSettings({
  config,
  defaultProvider,
  playing,
  allowPreview = true,
  saving,
  error,
  onSave,
  onCancel,
}: {
  config: SpeechConfig;
  defaultProvider?: Provider;
  playing: boolean;
  allowPreview?: boolean;
  saving: boolean;
  error: string;
  onSave: (draft: SpeechUpdate, preview: boolean) => void;
  onCancel: () => void;
}) {
  const profile = (provider: Provider) =>
    provider === config.provider ? config : config.profiles?.[provider];
  const initial = (provider: Provider, address?: string): Draft => {
    const saved = profile(provider);
    const baseUrl = address ?? saved?.baseUrl ?? providers[provider].baseUrl;
    const same = saved?.baseUrl === endpoint(baseUrl);
    return {
      provider,
      baseUrl,
      revision: config.revision,
      model: same ? saved.model : undefined,
      voice: same ? saved.voice : "",
    };
  };
  const native = nativeProvider();
  const initialProvider = defaultProvider ?? config.provider;
  const [draft, setDraft] = useState(() =>
    initial(
      systemSpeech(initialProvider) ? (native ?? "fish") : initialProvider,
    ),
  );
  const [confirmed, setConfirmed] = useState(true);
  const [manual, setManual] = useState(false);
  const [voicesOpen, setVoicesOpen] = useState(false);
  const [previewState, setPreviewState] = useState<{
    target: string;
    status: "loading" | "playing";
  } | null>(null);
  const [previewError, setPreviewError] = useState("");
  const previewAbortRef = useRef<AbortController | null>(null);
  const previewAudioRef = useRef<HTMLAudioElement | null>(null);
  const previewUrlRef = useRef<string | null>(null);
  const previewRunRef = useRef(0);
  const { provider, voice, baseUrl, key } = draft;
  const system = systemSpeech(provider);
  const local = localSpeech(provider);
  const required =
    provider === "openai" || provider === "elevenlabs" || provider === "kokoro";
  const saved = profile(provider);
  const same = saved?.baseUrl === endpoint(baseUrl);
  const keepKey = same && saved.hasKey;
  const recent = same ? saved.recent : undefined;
  const voiceName =
    draft.voiceName ?? recent?.find((item) => item.id === voice.trim())?.name;
  const selectVoice = (voice: string) =>
    setDraft({ ...draft, voice, voiceName: undefined });
  const { options, model, origin, refresh, loading } = useSpeechModels(
    draft,
    keepKey,
    confirmed,
  );
  const {
    voices: serviceVoices,
    loading: voicesLoading,
    refresh: refreshVoices,
  } = useSpeechVoices(draft, keepKey, confirmed);
  const stopPreview = () => {
    previewRunRef.current++;
    previewAbortRef.current?.abort();
    previewAbortRef.current = null;
    if (previewAudioRef.current) {
      previewAudioRef.current.onended = previewAudioRef.current.onerror = null;
      previewAudioRef.current.pause();
      previewAudioRef.current = null;
    }
    if (previewUrlRef.current) {
      URL.revokeObjectURL(previewUrlRef.current);
      previewUrlRef.current = null;
    }
    setPreviewState(null);
  };
  useEffect(() => stopPreview, [provider, baseUrl, model]);
  useEffect(() => () => stopPreview(), []);
  const hasUsableKey =
    !requiresKey(provider, endpoint(baseUrl)) ||
    !!(key === undefined ? keepKey : key.trim());
  const canPreviewVoice = (candidateVoice: string) =>
    typeof api.previewSpeech === "function" &&
    !saving &&
    hasUsableKey &&
    (system || !!endpoint(baseUrl)) &&
    (!required || !!candidateVoice.trim()) &&
    (options.length === 0 || !!model.trim()) &&
    !(loading && draft.model === undefined);
  const auditionVoice = async (target: string, candidateVoice: string) => {
    if (previewState?.target === target) {
      stopPreview();
      return;
    }
    if (!canPreviewVoice(candidateVoice)) return;
    stopPreview();
    setPreviewError("");
    const run = ++previewRunRef.current;
    const controller = new AbortController();
    previewAbortRef.current = controller;
    setPreviewState({ target, status: "loading" });
    try {
      const payload = {
        provider,
        baseUrl: endpoint(baseUrl),
        model: model.trim(),
        voice: candidateVoice.trim(),
        revision: draft.revision,
        ...(key !== undefined ? { key } : {}),
        text: previewSampleText(candidateVoice),
      };
      const blob = await api.previewSpeech(payload, controller.signal);
      if (run !== previewRunRef.current || controller.signal.aborted) return;
      const url = URL.createObjectURL(blob);
      const audio = new Audio();
      previewUrlRef.current = url;
      previewAudioRef.current = audio;
      audio.onended = () => {
        if (run === previewRunRef.current) stopPreview();
      };
      audio.onerror = () => {
        if (run !== previewRunRef.current) return;
        stopPreview();
        setPreviewError(t("无法播放试听音频，请检查服务和音频格式"));
      };
      audio.src = url;
      await audio.play();
      if (run !== previewRunRef.current) {
        audio.pause();
        return;
      }
      setPreviewState({ target, status: "playing" });
    } catch (cause) {
      if (run !== previewRunRef.current || controller.signal.aborted) return;
      stopPreview();
      setPreviewError(
        cause instanceof Error
          ? cause.message
          : t("试听失败，请检查朗读服务与音色"),
      );
    }
  };
  const invalid =
    (required && !voice.trim()) ||
    (options.length > 0 && !model.trim()) ||
    (loading && draft.model === undefined);
  const save = (preview: boolean) => {
    stopPreview();
    const next: SpeechUpdate = { ...draft, model };
    if (draft.voiceName === undefined) delete next.voiceName;
    onSave(next, preview);
  };
  return (
    <fieldset disabled={saving} className="flex min-w-0 flex-col gap-3">
      <SpeechSelect
        label={t("朗读服务")}
        value={provider}
        options={(Object.keys(providers) as Provider[])
          .filter((id) => !systemSpeech(id) || id === native)
          .map((id) => ({ id, name: providers[id].name() }))}
        onChange={(id) => {
          setConfirmed(true);
          setManual(false);
          setDraft(initial(id as Provider));
        }}
      />
      {!system && (
        <label className="grid gap-1 text-xs">
          {t("API 地址")}
          <Input
            value={baseUrl}
            spellCheck={false}
            placeholder={providers[provider].baseUrl}
            onBlur={() => setConfirmed(true)}
            onChange={(event) => {
              const address = event.target.value;
              if (endpoint(address) === endpoint(baseUrl)) {
                setDraft({ ...draft, baseUrl: address });
              } else {
                setConfirmed(false);
                setManual(false);
                setDraft(initial(provider, address));
              }
            }}
          />
        </label>
      )}
      {!local && (
        <div className="space-y-1">
          <label className="grid gap-1 text-xs">
            API Key
            <Input
              type="password"
              autoComplete="new-password"
              value={key ?? ""}
              placeholder={
                keepKey && key !== ""
                  ? t("已保存，留空保留")
                  : provider === "openai"
                    ? t("本地服务可留空")
                    : "API Key"
              }
              onBlur={() => setConfirmed(true)}
              onChange={(event) => {
                setConfirmed(false);
                setDraft({ ...draft, key: event.target.value || undefined });
              }}
            />
          </label>
          {keepKey && !key && (
            <Button
              variant="link"
              size="xs"
              className="px-0"
              onClick={() =>
                setDraft({ ...draft, key: key === "" ? undefined : "" })
              }
            >
              {key === "" ? t("撤销清除密钥") : t("清除密钥")}
            </Button>
          )}
          {saved?.hasKey && !keepKey && (
            <p className="text-xs text-muted-foreground">
              {t("更改地址后，保存会移除此服务的原密钥。")}
            </p>
          )}
        </div>
      )}
      {options.length > 0 && (
        <div className="grid min-w-0 gap-1 text-xs">
          <div className="flex flex-wrap items-center gap-1">
            {t("朗读模型")}
            <span aria-live="polite" className="text-muted-foreground">
              {origin}
            </span>
            {refresh && (
              <Button
                size="icon-xs"
                variant="ghost"
                aria-label={t("刷新模型")}
                title={t("刷新模型")}
                disabled={loading}
                onClick={refresh}
              >
                <RefreshCw
                  className={loading ? "motion-safe:animate-spin" : ""}
                />
              </Button>
            )}
            <Button
              size="xs"
              variant="link"
              className="ml-auto h-5 px-0"
              aria-label={t("手动输入模型名")}
              onClick={() => setManual(!manual)}
            >
              {manual ? t("返回列表") : t("手动输入")}
            </Button>
          </div>
          {manual ? (
            <Input
              aria-label={t("手动输入模型名")}
              value={model}
              spellCheck={false}
              onChange={(event) =>
                setDraft({ ...draft, model: event.target.value })
              }
            />
          ) : (
            <SpeechSelect
              label={t("朗读模型")}
              value={model}
              options={options}
              onChange={(model) => setDraft({ ...draft, model })}
            />
          )}
        </div>
      )}
      <div className="grid gap-1 text-xs">
        <div className="flex flex-wrap items-center gap-1">
          <span>
            {system
              ? t("音色名称（可选）")
              : required
                ? t("音色 ID")
                : t("音色 ID（可选）")}
          </span>
          {refreshVoices && (
            <Button
              size="icon-xs"
              variant="ghost"
              aria-label={t("刷新音色")}
              title={t("刷新音色")}
              disabled={voicesLoading}
              onClick={refreshVoices}
            >
              <RefreshCw
                className={voicesLoading ? "motion-safe:animate-spin" : ""}
              />
            </Button>
          )}
        </div>
        {!!serviceVoices.length && (
          <Popover open={voicesOpen} onOpenChange={setVoicesOpen}>
            <PopoverTrigger
              render={
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  aria-label={t("服务音色")}
                  className="w-full min-w-0 justify-between font-normal"
                />
              }
            >
              <span className="truncate">
                {serviceVoices.find((item) => item.id === voice.trim())?.name ||
                  serviceVoices.find((item) => item.id === voice.trim())?.id ||
                  t("选择服务音色（{{count}} 个，支持逐个试听）", {
                    count: serviceVoices.length,
                  })}
              </span>
              <ChevronDown className="size-3.5 shrink-0 text-muted-foreground" />
            </PopoverTrigger>
            <PopoverContent
              align="start"
              className="max-h-60 w-72 max-w-[calc(100vw-2rem)] overflow-y-auto p-1 [-webkit-app-region:no-drag]"
            >
              <div className="space-y-0.5" role="listbox" aria-label={t("服务音色列表")}>
                {serviceVoices.map((option) => {
                  const selected = option.id === voice.trim();
                  const targetKey = `voice:${option.id}`;
                  const itemPreview =
                    previewState?.target === targetKey
                      ? previewState.status
                      : null;
                  const label = option.name || option.id;
                  return (
                    <div
                      key={option.id}
                      className="flex items-center gap-1 rounded-sm pr-0.5 hover:bg-accent/70"
                    >
                      <button
                        type="button"
                        role="option"
                        aria-selected={selected}
                        className="flex min-w-0 flex-1 items-center gap-1.5 px-2 py-1.5 text-left text-xs"
                        onClick={() => {
                          selectVoice(option.id);
                          setVoicesOpen(false);
                        }}
                      >
                        <Check
                          className={
                            selected
                              ? "size-3.5 shrink-0 text-primary"
                              : "size-3.5 shrink-0 opacity-0"
                          }
                        />
                        <span className="truncate" title={option.id}>
                          {label}
                        </span>
                      </button>
                      <Button
                        type="button"
                        size="icon-xs"
                        variant={itemPreview ? "secondary" : "ghost"}
                        disabled={!canPreviewVoice(option.id)}
                        aria-label={
                          itemPreview
                            ? t("停止试听 {{voice}}", { voice: label })
                            : t("试听 {{voice}}", { voice: label })
                        }
                        title={
                          itemPreview
                            ? t("停止试听")
                            : t("试听 {{voice}}", { voice: label })
                        }
                        onClick={(event) => {
                          event.stopPropagation();
                          void auditionVoice(targetKey, option.id);
                        }}
                      >
                        {itemPreview === "loading" ? (
                          <LoaderCircle className="size-3.5 motion-safe:animate-spin" />
                        ) : itemPreview === "playing" ? (
                          <Square className="size-3" />
                        ) : (
                          <Volume2 className="size-3.5" />
                        )}
                      </Button>
                    </div>
                  );
                })}
              </div>
            </PopoverContent>
          </Popover>
        )}
        <div className="flex gap-1.5">
          <Input
            aria-label={system ? t("音色名称（可选）") : t("音色 ID")}
            autoComplete="off"
            spellCheck={false}
            required={required}
            value={voice}
            placeholder={
              system
                ? t("留空自动选择中英文音色")
                : required
                  ? t("手动输入音色 ID")
                  : t("留空使用默认音色")
            }
            onChange={(event) => selectVoice(event.target.value)}
          />
          <Button
            type="button"
            size="icon-sm"
            variant={previewState?.target === "current" ? "secondary" : "outline"}
            className="shrink-0"
            disabled={!canPreviewVoice(voice)}
            aria-label={
              previewState?.target === "current"
                ? t("停止试听当前音色")
                : t("试听当前音色")
            }
            title={
              previewState?.target === "current"
                ? t("停止试听")
                : t("不保存配置，直接试听当前音色")
            }
            onClick={() => void auditionVoice("current", voice)}
          >
            {previewState?.target === "current" &&
            previewState.status === "loading" ? (
              <LoaderCircle className="size-3.5 motion-safe:animate-spin" />
            ) : previewState?.target === "current" &&
              previewState.status === "playing" ? (
              <Square className="size-3" />
            ) : (
              <Volume2 className="size-3.5" />
            )}
          </Button>
          {!!recent?.length && (
            <SpeechSelect
              label={t("最近使用")}
              options={recent}
              onChange={selectVoice}
            />
          )}
        </div>
        {previewError && (
          <p role="alert" className="text-xs text-destructive">
            {previewError}
          </p>
        )}
        {voice.trim() && (
          <Input
            aria-label={t("音色备注（可选）")}
            placeholder={t("音色备注（可选）")}
            value={voiceName ?? ""}
            onChange={(event) =>
              setDraft({ ...draft, voiceName: event.target.value })
            }
          />
        )}
      </div>
      {playing && (
        <p className="text-xs text-muted-foreground">
          {t("保存后，换音色从下一句生效；换服务、地址或模型会停止朗读。")}
        </p>
      )}
      {error && (
        <p role="alert" className="text-xs text-destructive">
          {error}
        </p>
      )}
      <div className="flex flex-wrap justify-end gap-1">
        <Button
          size="sm"
          variant="ghost"
          onClick={() => {
            stopPreview();
            onCancel();
          }}
        >
          {t("取消")}
        </Button>
        <Button
          size="sm"
          variant="outline"
          disabled={invalid}
          onClick={() => save(false)}
        >
          {t("保存")}
        </Button>
        {!playing && allowPreview && (
          <Button size="sm" disabled={invalid} onClick={() => save(true)}>
            {t("保存并试听")}
          </Button>
        )}
      </div>
    </fieldset>
  );
}
