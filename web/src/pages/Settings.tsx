import { useTranslation } from "react-i18next";
import { Card, CardBody, CardHeader, CardTitle } from "@/components/ui/card";
import { Badge, type Tone } from "@/components/ui/badge";

const STATES: Tone[] = ["normal", "degraded", "critical", "stale", "unknown", "unconfigured"];

// Preferences and the fixed glossary of state terms (UI-DESIGN-SYSTEM 3.1).
export function SettingsPage() {
  const { t } = useTranslation();
  return (
    <Card>
      <CardHeader>
        <CardTitle>{t("settings.title")}</CardTitle>
      </CardHeader>
      <CardBody className="space-y-3">
        <p className="text-sm text-slate-300" data-testid="language-hint">{t("settings.languageHint")}</p>
        <div className="flex flex-wrap gap-2" data-testid="state-glossary">
          {STATES.map((s) => (
            <Badge key={s} tone={s}>
              {t(`status.${s}`)}
            </Badge>
          ))}
        </div>
      </CardBody>
    </Card>
  );
}
