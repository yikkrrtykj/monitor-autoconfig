import i18n from "i18next";
import { initReactI18next } from "react-i18next";
import zhCN from "./locales/zh-CN";
import enUS from "./locales/en-US";

export const LANGUAGES = ["zh-CN", "en-US"] as const;
export type Language = (typeof LANGUAGES)[number];
export const DEFAULT_LANGUAGE: Language = "zh-CN";

// FRONTEND-CONTRACT 4.4: zh* → zh-CN, en* → en-US, otherwise zh-CN. Used
// only until the user's stored preference is known.
export function browserLanguage(langs: readonly string[] = navigator.languages ?? [navigator.language]): Language {
  for (const l of langs) {
    const v = l.toLowerCase();
    if (v.startsWith("zh")) return "zh-CN";
    if (v.startsWith("en")) return "en-US";
  }
  return DEFAULT_LANGUAGE;
}

export function isLanguage(v: unknown): v is Language {
  return typeof v === "string" && (LANGUAGES as readonly string[]).includes(v);
}

export const resources = { "zh-CN": { translation: zhCN }, "en-US": { translation: enUS } } as const;

void i18n.use(initReactI18next).init({
  resources,
  lng: browserLanguage(),
  fallbackLng: false,
  interpolation: { escapeValue: false },
  returnNull: false,
  // A missing key is a defect (scripts/check-i18n.mjs), never shown as text.
  saveMissing: false,
});

export default i18n;
