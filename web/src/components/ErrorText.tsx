import { useTranslation } from "react-i18next";
import { ApiError } from "@/lib/api";

// Errors are shown from the stable code/reason only (the API message is an
// English diagnostic and is never displayed or parsed).
export function useErrorText() {
  const { t, i18n } = useTranslation();
  return (e: unknown): string => {
    if (e instanceof ApiError) {
      const rk = `errors.reason.${e.reason ?? ""}`;
      if (e.reason && i18n.exists(rk)) {
        return t(rk as "errors.reason.config_schema_invalid", {
          ...(e.params ?? {}),
          interpolation: { escapeValue: false },
        });
      }
      const ck = `errors.code.${e.code}`;
      if (i18n.exists(ck)) return t(ck as "errors.code.internal");
    }
    return t("errors.code.internal");
  };
}

export function ErrorText({ error }: { error: unknown }) {
  const text = useErrorText();
  if (!error) return null;
  const code = error instanceof ApiError ? (error.reason ?? error.code) : "internal";
  return (
    <p role="alert" data-testid="error" data-code={code} className="text-sm text-state-critical">
      {text(error)}
    </p>
  );
}
