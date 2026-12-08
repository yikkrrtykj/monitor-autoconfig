import { useTranslation } from "react-i18next";
import { Input } from "@/components/ui/input";

// V2.0-E E3: the Feishu channel and alert rules of the draft. The webhook
// and the signing secret are write-only: the draft only ever shows whether
// they are set; typed values are sent once on save and then cleared.

export interface DraftFeishu {
  enabled?: boolean;
  webhook?: { $secret?: { set?: boolean } };
  sign_secret?: { $secret?: { set?: boolean } };
  mentions?: string[];
  language?: string;
  categories?: string[];
  sustain_seconds?: number;
  recover_seconds?: number;
}

export const NOTIFY_CATEGORIES = [
  "infra",
  "ap_icmp",
  "ap_controller",
  "player_ping",
] as const;
const DEFAULT_CATEGORIES = ["infra", "ap_icmp", "ap_controller"];

export function parseDraftFeishu(text: string): DraftFeishu | null {
  try {
    const parsed = JSON.parse(text) as {
      notifications?: { feishu?: DraftFeishu };
    } | null;
    if (!parsed || typeof parsed !== "object") return null;
    return parsed.notifications?.feishu ?? {};
  } catch {
    return null;
  }
}

// patchFeishu returns text with notifications.feishu updated (secrets kept
// as they are unless values are given).
export function patchFeishu(
  text: string,
  patch: Partial<DraftFeishu>,
  secrets?: { webhook?: string; sign?: string },
): string {
  const obj = JSON.parse(text) as Record<string, unknown>;
  const notif = (
    obj.notifications && typeof obj.notifications === "object"
      ? { ...(obj.notifications as Record<string, unknown>) }
      : {}
  ) as Record<string, unknown>;
  const cur = {
    ...((notif.feishu && typeof notif.feishu === "object"
      ? notif.feishu
      : {}) as Record<string, unknown>),
    ...patch,
  } as Record<string, unknown>;
  if (secrets?.webhook) cur.webhook = { $secret: { value: secrets.webhook } };
  if (secrets?.sign) cur.sign_secret = { $secret: { value: secrets.sign } };
  for (const k of ["sustain_seconds", "recover_seconds"])
    if (!cur[k] || Number.isNaN(cur[k])) delete cur[k];
  if (Array.isArray(cur.mentions) && cur.mentions.length === 0)
    delete cur.mentions;
  if (!cur.language) delete cur.language;
  notif.feishu = cur;
  obj.notifications = notif;
  return JSON.stringify(obj, null, 2);
}

export function NotifyForm({
  draft,
  onPatch,
  webhook,
  setWebhook,
  sign,
  setSign,
}: {
  draft: DraftFeishu;
  onPatch: (p: Partial<DraftFeishu>) => void;
  webhook: string;
  setWebhook: (v: string) => void;
  sign: string;
  setSign: (v: string) => void;
}) {
  const { t } = useTranslation();
  const cats = draft.categories ?? DEFAULT_CATEGORIES;
  const toggle = (c: string) =>
    onPatch({
      categories: cats.includes(c) ? cats.filter((x) => x !== c) : [...cats, c],
    });
  return (
    <div
      className="space-y-2 rounded border border-bg-3 bg-bg-0/40 p-2.5 text-xs"
      data-testid="config-notify-section"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="font-semibold text-slate-200">
          {t("config.notify.title")}
        </span>
        <label className="flex items-center gap-1 text-slate-300">
          <input
            type="checkbox"
            data-testid="notify-enabled"
            checked={Boolean(draft.enabled)}
            onChange={(e) => onPatch({ enabled: e.target.checked })}
          />
          {t("config.notify.enabled")}
        </label>
      </div>
      <p className="text-[11px] text-slate-500">{t("config.notify.hint")}</p>
      <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
        <label className="space-y-0.5 text-slate-400">
          <span>{t("config.notify.webhook")}</span>
          <Input
            type="password"
            autoComplete="off"
            data-testid="notify-webhook"
            value={webhook}
            onChange={(e) => setWebhook(e.target.value)}
            placeholder={t("config.notify.webhookPlaceholder")}
          />
          <span className="block text-[11px] text-slate-500">
            {draft.webhook?.$secret?.set
              ? t("config.notify.secretKeep")
              : t("config.notify.secretEmpty")}
          </span>
        </label>
        <label className="space-y-0.5 text-slate-400">
          <span>{t("config.notify.sign")}</span>
          <Input
            type="password"
            autoComplete="off"
            data-testid="notify-sign"
            value={sign}
            onChange={(e) => setSign(e.target.value)}
          />
          <span className="block text-[11px] text-slate-500">
            {draft.sign_secret?.$secret?.set
              ? t("config.notify.secretKeep")
              : t("config.notify.secretEmpty")}
          </span>
        </label>
        <label className="space-y-0.5 text-slate-400">
          <span>{t("config.notify.language")}</span>
          <select
            className="h-8 w-full rounded border border-bg-3 bg-bg-1 px-1 text-xs text-slate-200"
            data-testid="notify-language"
            value={draft.language ?? "zh-CN"}
            onChange={(e) => onPatch({ language: e.target.value })}
          >
            <option value="zh-CN">{t("config.notify.lang.zh")}</option>
            <option value="en-US">{t("config.notify.lang.en")}</option>
          </select>
        </label>
        <label className="space-y-0.5 text-slate-400">
          <span>{t("config.notify.mentions")}</span>
          <Input
            data-testid="notify-mentions"
            value={(draft.mentions ?? []).join(",")}
            placeholder={t("config.notify.mentionsPlaceholder")}
            onChange={(e) =>
              onPatch({
                mentions: e.target.value
                  .split(",")
                  .map((x) => x.trim())
                  .filter(Boolean),
              })
            }
          />
        </label>
        <label className="space-y-0.5 text-slate-400">
          <span>{t("config.notify.sustain")}</span>
          <Input
            type="number"
            data-testid="notify-sustain"
            placeholder={String(60)}
            value={draft.sustain_seconds ? String(draft.sustain_seconds) : ""}
            onChange={(e) =>
              onPatch({ sustain_seconds: Number(e.target.value) || 0 })
            }
          />
        </label>
        <label className="space-y-0.5 text-slate-400">
          <span>{t("config.notify.recover")}</span>
          <Input
            type="number"
            data-testid="notify-recover"
            placeholder={String(60)}
            value={draft.recover_seconds ? String(draft.recover_seconds) : ""}
            onChange={(e) =>
              onPatch({ recover_seconds: Number(e.target.value) || 0 })
            }
          />
        </label>
      </div>
      <fieldset className="flex flex-wrap gap-3 text-slate-300">
        <legend className="mb-1 text-slate-400">
          {t("config.notify.categories")}
        </legend>
        {NOTIFY_CATEGORIES.map((c) => (
          <label key={c} className="flex items-center gap-1">
            <input
              type="checkbox"
              data-testid={`notify-category-${c}`}
              checked={cats.includes(c)}
              onChange={() => toggle(c)}
            />
            {t(`alerts.category.${c}`)}
          </label>
        ))}
      </fieldset>
      <p className="text-[11px] text-slate-500">
        {t("config.notify.playerHint")}
      </p>
    </div>
  );
}
