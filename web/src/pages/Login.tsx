import { useState, type FormEvent } from "react";
import { useTranslation } from "react-i18next";
import { useLogin } from "@/lib/session";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Card, CardBody, CardHeader, CardTitle } from "@/components/ui/card";
import { ErrorText } from "@/components/ErrorText";
import { Select } from "@/components/ui/select";
import { LANGUAGES } from "@/i18n";

export function LoginPage() {
  const { t, i18n } = useTranslation();
  const login = useLogin();
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const submit = (e: FormEvent) => {
    e.preventDefault();
    login.mutate({ username, password });
  };
  return (
    <div className="flex min-h-screen items-center justify-center p-4">
      <Card className="w-full max-w-sm">
        <CardHeader>
          <CardTitle>{t("common.appName")}</CardTitle>
          <Select
            testId="language-select"
            label={t("common.language")}
            value={i18n.language}
            onValueChange={(l) => void i18n.changeLanguage(l)}
            options={LANGUAGES.map((l) => ({ value: l, label: t(`common.languages.${l}`) }))}
          />
        </CardHeader>
        <CardBody>
          <form className="space-y-3" onSubmit={submit}>
            <label className="block space-y-1 text-xs text-slate-400">
              <span>{t("common.username")}</span>
              <Input name="username" autoComplete="username" value={username} onChange={(e) => setUsername(e.target.value)} required />
            </label>
            <label className="block space-y-1 text-xs text-slate-400">
              <span>{t("common.password")}</span>
              <Input name="password" type="password" autoComplete="current-password" value={password} onChange={(e) => setPassword(e.target.value)} required />
            </label>
            <ErrorText error={login.error} />
            <Button type="submit" className="w-full" disabled={login.isPending} data-testid="login-submit">
              {t("common.signIn")}
            </Button>
          </form>
        </CardBody>
      </Card>
    </div>
  );
}
