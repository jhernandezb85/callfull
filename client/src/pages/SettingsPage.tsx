import { useEffect, useState, type ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Bot, Unlink, Server, KeyRound, BookOpen, Clock, Eraser, History } from "lucide-react";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { McpKeys } from "@/components/domain/session/McpDialog";
import { apiGet } from "@/lib/api";
import {
  CLEANUP_LIMITS,
  ORIGIN_LABEL,
  getCleanupSettings,
  listDeletions,
  putCleanupSettings,
  type CleanupSettings,
} from "@/services/cleanup";
import { EXTENSION_DOWNLOAD_URL } from "@/lib/passkey";
import { cn } from "@/lib/utils";
import { useSessions } from "@/stores/sessions";

type Tab = "mcp" | "cleanup" | "orphans" | "deleted" | "system";

const TABS: { id: Tab; label: string; icon: ReactNode }[] = [
  { id: "mcp", label: "MCP", icon: <Bot className="h-4 w-4" /> },
  { id: "cleanup", label: "Limpieza de números", icon: <Eraser className="h-4 w-4" /> },
  { id: "orphans", label: "Números desvinculados", icon: <Unlink className="h-4 w-4" /> },
  { id: "deleted", label: "Números borrados", icon: <History className="h-4 w-4" /> },
  { id: "system", label: "Sistema", icon: <Server className="h-4 w-4" /> },
];

const TAB_KEY = "astracalls.settingsTab";

const loadTab = (): Tab => {
  try {
    const t = localStorage.getItem(TAB_KEY) as Tab | null;
    if (t && TABS.some((x) => x.id === t)) return t;
  } catch {
    /* sin almacenamiento */
  }
  return "mcp";
};

export const SettingsPage = () => {
  const [tab, setTab] = useState<Tab>(loadTab);
  useEffect(() => {
    try {
      localStorage.setItem(TAB_KEY, tab);
    } catch {
      /* sin almacenamiento */
    }
  }, [tab]);

  return (
    <div className="flex flex-col gap-6 md:flex-row">
      <nav className="flex shrink-0 gap-1 overflow-x-auto md:w-56 md:flex-col" aria-label="Secciones de configuración">
        {TABS.map((t) => (
          <button
            key={t.id}
            onClick={() => setTab(t.id)}
            className={cn(
              "flex shrink-0 items-center gap-2 rounded-xl px-3 py-2 text-left text-sm outline-none transition-colors focus-visible:ring-2 focus-visible:ring-ring",
              tab === t.id ? "bg-accent font-medium text-accent-foreground" : "text-foreground/70 hover:bg-muted",
            )}
          >
            {t.icon}
            {t.label}
          </button>
        ))}
      </nav>
      <div className="min-w-0 flex-1">
        {tab === "mcp" && <McpTab />}
        {tab === "cleanup" && <CleanupTab />}
        {tab === "orphans" && <OrphansTab />}
        {tab === "deleted" && <DeletedTab />}
        {tab === "system" && <SystemTab />}
      </div>
    </div>
  );
};

// ---------- MCP ----------
const McpTab = () => (
  <Card>
    <CardHeader>
      <CardTitle>Llave MCP de administrador</CardTitle>
      <CardDescription>
        Una sola conexión MCP para todas las cuentas (números) de este servidor: el agente elige el número en cada acción.
        Usa solo lectura para analizar conversaciones sin riesgo de enviar nada. Las llaves de un solo número se crean en
        el botón MCP de cada cuenta.
      </CardDescription>
    </CardHeader>
    <CardContent>
      <McpKeys />
    </CardContent>
  </Card>
);

// ---------- Números desvinculados ----------
type Orphan = {
  sessionId: string;
  name: string;
  phone: string;
  chatwootUrl: string;
  accountId: number;
  orphanSince: number;
  purgeAt: number;
};

const fmtDateTime = (ms: number) =>
  new Date(ms).toLocaleString("es-PE", { dateStyle: "short", timeStyle: "short" });

const fmtLeft = (ms: number) => {
  if (ms <= 0) return "en cualquier momento";
  const h = Math.floor(ms / 3_600_000);
  const m = Math.floor((ms % 3_600_000) / 60_000);
  return h > 0 ? `${h} h ${m} min` : `${m} min`;
};

const useNow = (every: number) => {
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), every);
    return () => clearInterval(t);
  }, [every]);
  return now;
};

const fmtGrace = (h: number) => (h % 24 === 0 ? `${h / 24} ${h / 24 === 1 ? "día" : "días"}` : `${h} horas`);

// ---------- Limpieza de números ----------
const CleanupTab = () => {
  const qc = useQueryClient();
  const { data, isLoading, isError } = useQuery({ queryKey: ["cleanup-settings"], queryFn: getCleanupSettings });
  const [form, setForm] = useState<CleanupSettings | null>(null);
  const [saving, setSaving] = useState(false);
  useEffect(() => {
    if (data) setForm(data);
  }, [data]);

  const L = CLEANUP_LIMITS;
  const num = (v: string) => (v === "" ? NaN : Number(v));
  const graceDays = form ? Math.round(form.orphan_grace_hours / 24) : 0;
  const valid =
    !!form &&
    Number.isInteger(form.orphan_grace_hours) &&
    form.orphan_grace_hours >= L.graceMin &&
    form.orphan_grace_hours <= L.graceMax &&
    graceDays >= 1 &&
    graceDays <= L.graceMax / 24 &&
    Number.isInteger(form.orphan_sweep_hours) &&
    form.orphan_sweep_hours >= L.sweepMin &&
    form.orphan_sweep_hours <= L.sweepMax;
  const dirty = !!form && !!data && JSON.stringify(form) !== JSON.stringify(data);

  const save = async () => {
    if (!form || !valid) return;
    setSaving(true);
    try {
      const saved = await putCleanupSettings(form);
      qc.setQueryData(["cleanup-settings"], saved);
      void qc.invalidateQueries({ queryKey: ["orphans"] });
      toast.success("Configuración guardada");
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setSaving(false);
    }
  };

  return (
    <Card>
      <CardHeader>
        <CardTitle>Limpieza de números</CardTitle>
        <CardDescription>
          Un número nunca se borra solo por desconectarse. Solo pasa esto: si se borra la bandeja de ese número en ChatFull,
          el número se desconecta y queda guardado durante el plazo de abajo. En ese tiempo puedes recuperarlo con todo su
          historial. Pasado el plazo, se borra.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        {isLoading && <p className="text-sm text-muted-foreground">Cargando…</p>}
        {isError && <p className="text-sm text-destructive">No se pudo cargar la configuración.</p>}
        {form && (
          <>
            <label className="flex items-center justify-between gap-3 text-sm">
              <span>
                <span className="font-medium">Limpieza automática activada</span>
                <span className="block text-xs text-muted-foreground">
                  Apagada: ningún número se desconecta ni se borra, aunque se borre su bandeja en ChatFull.
                </span>
              </span>
              <Switch
                checked={form.orphan_cleanup_enabled}
                onCheckedChange={(v) => setForm({ ...form, orphan_cleanup_enabled: v })}
                aria-label="Limpieza automática activada"
              />
            </label>
            <label className="flex items-center justify-between gap-3 text-sm">
              <span>
                <span className="font-medium">Desconectar el número en cuanto se borra su bandeja en ChatFull</span>
                <span className="block text-xs text-muted-foreground">
                  Apagado: el número sigue conectado hasta que venza el plazo y entonces se borra.
                </span>
              </span>
              <Switch
                checked={form.orphan_logout}
                onCheckedChange={(v) => setForm({ ...form, orphan_logout: v })}
                aria-label="Desvincular el número al detectar que su bandeja en ChatFull se borró"
              />
            </label>
            <label className="flex flex-wrap items-center justify-between gap-3 text-sm">
              <span>
                <span className="font-medium">
                  Días que se guarda un número cuya bandeja en ChatFull se borró (por defecto 30)
                </span>
                <span className="block text-xs text-muted-foreground">De 1 a {L.graceMax / 24} días.</span>
              </span>
              <Input
                type="number"
                min={1}
                max={L.graceMax / 24}
                className="w-28"
                value={Number.isNaN(form.orphan_grace_hours) ? "" : graceDays}
                onChange={(e) => setForm({ ...form, orphan_grace_hours: num(e.target.value) * 24 })}
              />
            </label>
            <label className="flex flex-wrap items-center justify-between gap-3 text-sm">
              <span>
                <span className="font-medium">Cada cuántas horas se revisa si las bandejas siguen existiendo en ChatFull</span>
                <span className="block text-xs text-muted-foreground">
                  De {L.sweepMin} a {L.sweepMax} horas (por defecto 12).
                </span>
              </span>
              <Input
                type="number"
                min={L.sweepMin}
                max={L.sweepMax}
                className="w-28"
                value={Number.isNaN(form.orphan_sweep_hours) ? "" : form.orphan_sweep_hours}
                onChange={(e) => setForm({ ...form, orphan_sweep_hours: num(e.target.value) })}
              />
            </label>
            <p className="rounded-lg bg-muted p-3 text-xs text-muted-foreground">
              Los números sin bandeja en ChatFull (por ejemplo, conectados solo para recopilar conversaciones) nunca se borran
              automáticamente. Un número protegido tampoco se borra automáticamente, aunque se borre su bandeja en ChatFull.
            </p>
            {!valid && <p className="text-xs text-destructive">Revisa los valores: están fuera del rango permitido.</p>}
            <div className="flex justify-end">
              <Button onClick={save} disabled={!dirty || !valid || saving}>
                Guardar
              </Button>
            </div>
          </>
        )}
      </CardContent>
    </Card>
  );
};

// ---------- Números borrados ----------
const DeletedTab = () => {
  const { data, isLoading, isError } = useQuery({
    queryKey: ["deletions"],
    queryFn: () => listDeletions(50),
    refetchInterval: 60_000,
  });
  const rows = data ?? [];
  return (
    <Card>
      <CardHeader>
        <CardTitle>Números borrados</CardTitle>
        <CardDescription>
          Las últimas 50 cuentas que se borraron, con su origen (quién o qué las borró). Este registro se guarda en la
          base de datos y sobrevive a los reinicios.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-3">
        {isLoading && <p className="text-sm text-muted-foreground">Cargando…</p>}
        {isError && <p className="text-sm text-destructive">No se pudo cargar el registro.</p>}
        {!isLoading && !isError && rows.length === 0 && (
          <p className="rounded-lg border border-dashed p-4 text-center text-sm text-muted-foreground">
            Todavía no se ha borrado ningún número.
          </p>
        )}
        {rows.map((d) => (
          <div key={d.id} className="flex flex-wrap items-start justify-between gap-3 rounded-lg border p-3">
            <div className="min-w-0 space-y-1">
              <p className="text-sm font-medium">{d.name || d.sessionId}</p>
              {d.phone && <p className="font-mono text-xs text-muted-foreground">+{d.phone}</p>}
              {d.detail && <p className="break-all text-xs text-muted-foreground">{d.detail}</p>}
            </div>
            <div className="space-y-1 text-right">
              <Badge variant={d.origin === "api" ? "secondary" : "destructive"}>{ORIGIN_LABEL[d.origin] ?? d.origin}</Badge>
              <p className="text-xs text-muted-foreground">{fmtDateTime(d.deletedAt)}</p>
            </div>
          </div>
        ))}
      </CardContent>
    </Card>
  );
};

const OrphansTab = () => {
  const now = useNow(30_000);
  const { data, isLoading, isError } = useQuery({
    queryKey: ["orphans"],
    queryFn: () => apiGet<{ orphans: Orphan[] }>("/api/orphans"),
    refetchInterval: 60_000,
  });
  const { data: cleanup } = useQuery({ queryKey: ["cleanup-settings"], queryFn: getCleanupSettings });
  const rows = [...(data?.orphans ?? [])].sort((a, b) => a.purgeAt - b.purgeAt);

  return (
    <Card>
      <CardHeader>
        <CardTitle>Números desvinculados</CardTitle>
        <CardDescription>
          Números cuya bandeja se borró en ChatFull. Quedan desconectados y guardados
          {cleanup ? ` ${fmtGrace(cleanup.orphan_grace_hours)}` : " durante el plazo configurado"}: en ese tiempo puedes
          recuperarlos con todo su historial. Pasado el plazo se borran y ya no se pueden recuperar. Los números
          protegidos o sin bandeja en ChatFull nunca se borran automáticamente.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-3">
        {isLoading && <p className="text-sm text-muted-foreground">Cargando…</p>}
        {isError && <p className="text-sm text-destructive">No se pudo cargar la lista.</p>}
        {!isLoading && !isError && rows.length === 0 && (
          <p className="rounded-lg border border-dashed p-4 text-center text-sm text-muted-foreground">
            No hay números desvinculados.
          </p>
        )}
        {rows.map((o) => {
          const left = o.purgeAt - now;
          return (
            <div key={o.sessionId} className="flex flex-wrap items-start justify-between gap-3 rounded-lg border p-3">
              <div className="min-w-0 space-y-1">
                <p className="text-sm font-medium">{o.name || o.sessionId}</p>
                {o.phone && <p className="font-mono text-xs text-muted-foreground">+{o.phone}</p>}
                <p className="truncate text-xs text-muted-foreground">
                  {o.chatwootUrl ? `${o.chatwootUrl} · cuenta ${o.accountId}` : "Sin Chatwoot"}
                </p>
                <p className="text-xs text-muted-foreground">Desvinculado el {fmtDateTime(o.orphanSince)}</p>
              </div>
              <Badge variant={left < 3 * 3_600_000 ? "destructive" : "secondary"} className="gap-1">
                <Clock className="h-3 w-3" />
                Se borra en {fmtLeft(left)}
              </Badge>
            </div>
          );
        })}
      </CardContent>
    </Card>
  );
};

// ---------- Sistema ----------
type ServerConfig = {
  version?: string;
  commit?: string;
  startedAt?: number;
  maxCallsPerSession?: number;
  defaultTransport?: string;
  groupCalls?: boolean;
  publicIp?: string;
  publicIpSource?: string;
};

const fmtUptime = (ms: number) => {
  const d = Math.floor(ms / 86_400_000);
  const h = Math.floor((ms % 86_400_000) / 3_600_000);
  const m = Math.floor((ms % 3_600_000) / 60_000);
  if (d > 0) return `${d} d ${h} h`;
  if (h > 0) return `${h} h ${m} min`;
  return `${m} min`;
};

const Row = ({ label, children }: { label: string; children: ReactNode }) => (
  <div className="flex flex-wrap items-baseline justify-between gap-2 border-b py-2 last:border-0">
    <span className="text-sm text-muted-foreground">{label}</span>
    <span className="min-w-0 break-all text-right text-sm">{children}</span>
  </div>
);

const SystemTab = () => {
  const now = useNow(60_000);
  const sessions = useSessions((s) => s.sessions);
  const { data, isError } = useQuery({
    queryKey: ["config-system"],
    queryFn: () => apiGet<ServerConfig>("/api/config"),
    refetchInterval: 60_000,
  });
  const connected = sessions.filter((s) => s.state === "open").length;

  return (
    <div className="space-y-6">
      <Card>
        <CardHeader>
          <CardTitle>Servidor</CardTitle>
        </CardHeader>
        <CardContent>
          <Row label="Estado">
            {isError ? <Badge variant="destructive">Sin respuesta</Badge> : <Badge variant="success">En línea</Badge>}
          </Row>
          <Row label="Versión">
            <span className="font-mono">{data?.version || "—"}</span>
          </Row>
          <Row label="Commit">
            <span className="font-mono">{data?.commit ? data.commit.slice(0, 7) : "—"}</span>
          </Row>
          <Row label="Encendido hace">{data?.startedAt ? fmtUptime(now - data.startedAt) : "—"}</Row>
          <Row label="Cuentas">
            {connected} conectadas de {sessions.length}
          </Row>
          <Row label="Llamadas a la vez por cuenta">{data?.maxCallsPerSession ?? "—"}</Row>
          <Row label="Transporte de audio por defecto">{data?.defaultTransport || "WebRTC"}</Row>
          <Row label="Llamadas grupales">{data?.groupCalls ? "Activadas" : "Desactivadas"}</Row>
          {data?.publicIp && (
            <Row label="IP pública">
              <span className="font-mono">{data.publicIp}</span>
              {data.publicIpSource && <span className="text-muted-foreground"> ({data.publicIpSource})</span>}
            </Row>
          )}
        </CardContent>
      </Card>
      <Card>
        <CardHeader>
          <CardTitle>Recursos</CardTitle>
        </CardHeader>
        <CardContent className="flex flex-wrap gap-2">
          <Button variant="outline" asChild>
            <a href="/api-docs.html" target="_blank" rel="noopener noreferrer">
              <BookOpen className="h-4 w-4" />
              Documentación de la API
            </a>
          </Button>
          <Button variant="outline" asChild>
            <a href={EXTENSION_DOWNLOAD_URL} download title="Solo hace falta para conectar cuentas protegidas con passkey">
              <KeyRound className="h-4 w-4" />
              Extensión Passkey (.zip)
            </a>
          </Button>
        </CardContent>
      </Card>
    </div>
  );
};
