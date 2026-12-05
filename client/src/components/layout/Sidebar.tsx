import { useState } from "react";
import { Loader2, Plus, Trash2, Pencil, Settings, ShieldCheck } from "lucide-react";
import { toast } from "sonner";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";
import { ConfirmDialog } from "@/components/shared/ConfirmDialog";
import { setActiveSession, useSessions } from "@/stores/sessions";
import { createSession, deleteSession, renameSession } from "@/services/sessions";
import { showSession, showSettings, useView } from "@/stores/view";
import { phoneFromJid } from "@/utils/format";
import { useVersion } from "@/hooks/useVersion";
import type { SessionInfo, SessionState } from "@/types/session";

const dotClass: Record<SessionState, string> = {
  open: "bg-primary",
  qr: "bg-amber-500",
  connecting: "bg-muted-foreground/50",
  logged_out: "bg-destructive",
  pairing_code: "bg-amber-500",
  passkey_request: "bg-sky-400",
};

export const Sidebar = ({ onNavigate }: { onNavigate?: () => void }) => {
  const sessions = useSessions((s) => s.sessions);
  const activeId = useSessions((s) => s.activeId);
  const view = useView((s) => s.view);
  const [creating, setCreating] = useState(false);
  const [toDelete, setToDelete] = useState<SessionInfo | null>(null);
  const [editing, setEditing] = useState<{ id: string; name: string } | null>(null);
  const { label: version, commit } = useVersion();

  const onNew = async () => {
    setCreating(true);
    try {
      const { id } = await createSession("WhatsApp");
      setActiveSession(id);
      showSession();
      onNavigate?.();
    } catch (e) {
      toast.error((e as Error).message);
    } finally {
      setCreating(false);
    }
  };

  const saveName = async () => {
    if (!editing) return;
    const { id, name } = editing;
    const current = sessions.find((x) => x.id === id)?.name;
    setEditing(null);
    if (!name.trim() || name.trim() === current) return;
    try {
      await renameSession(id, name.trim());
    } catch (e) {
      toast.error((e as Error).message);
    }
  };

  const remove = async (id: string) => {
    try {
      await deleteSession(id);
    } catch (e) {
      toast.error((e as Error).message);
    }
  };

  return (
    <div className="flex h-full flex-col gap-1 p-3">
      <div className="flex items-center gap-2 px-2 pb-3 pt-1">
        <span className="inline-flex dark:rounded-lg dark:bg-white dark:px-2 dark:py-1.5">
          <img src="/logoCalls.png" alt="AstraCalls" className="h-7 w-auto select-none" draggable={false} />
        </span>
        {version && (
          <span className="font-mono text-[0.6rem] leading-none text-muted-foreground" title={commit ? `commit ${commit}` : "Versión en uso"}>
            {version}
          </span>
        )}
      </div>
      <Button className="w-full" onClick={onNew} disabled={creating}>
        {creating ? <Loader2 className="h-4 w-4 animate-spin" /> : <Plus className="h-4 w-4" />}
        Nueva cuenta
      </Button>
      <p className="px-3 pb-1 pt-4 text-[0.68rem] font-semibold uppercase tracking-wider text-muted-foreground">
        Cuentas
      </p>
      <div className="flex-1 space-y-1 overflow-y-auto pr-0.5">
        {sessions.map((s) => (
          <div
            key={s.id}
            role="button"
            tabIndex={0}
            onClick={() => {
              setActiveSession(s.id);
              showSession();
              onNavigate?.();
            }}
            className={cn(
              "group flex cursor-pointer items-center gap-2.5 rounded-xl px-3 py-2.5 text-sm transition-colors",
              view === "session" && s.id === activeId
                ? "bg-accent font-medium text-accent-foreground"
                : "text-foreground/70 hover:bg-muted",
            )}
          >
            <span className={cn("h-2.5 w-2.5 shrink-0 rounded-full ring-2 ring-card", dotClass[s.state])} />
            <div className="min-w-0 flex-1">
              {editing?.id === s.id ? (
                <input
                  id={`rename-${s.id}`}
                  autoFocus
                  maxLength={60}
                  value={editing.name}
                  aria-label="Nombre de la cuenta"
                  onClick={(e) => e.stopPropagation()}
                  onChange={(e) => setEditing({ id: s.id, name: e.target.value })}
                  onKeyDown={(e) => {
                    e.stopPropagation();
                    if (e.key === "Enter") void saveName();
                    if (e.key === "Escape") setEditing(null);
                  }}
                  onBlur={() => void saveName()}
                  className="w-full rounded-md border bg-background px-1.5 py-0.5 text-sm font-medium text-foreground outline-none focus:ring-1 focus:ring-primary"
                />
              ) : (
                <p className="flex items-center gap-1 truncate font-medium">
                  <span className="truncate">{s.name}</span>
                  {s.protected && (
                    <span title="Protegida: la limpieza automática no la toca" className="shrink-0">
                      <ShieldCheck className="h-3.5 w-3.5 text-emerald-600" aria-label="Protegida" />
                    </span>
                  )}
                </p>
              )}
              {phoneFromJid(s.jid) ? (
                <p className="truncate text-xs text-muted-foreground">{phoneFromJid(s.jid)}</p>
              ) : phoneFromJid(s.lastJid) ? (
                <p className="truncate text-xs text-muted-foreground">{phoneFromJid(s.lastJid)}</p>
              ) : null}
            </div>
            <button
              onClick={(e) => {
                e.stopPropagation();
                setEditing({ id: s.id, name: s.name });
              }}
              className="text-muted-foreground opacity-0 transition-opacity hover:text-foreground focus-visible:opacity-100 group-hover:opacity-100"
              aria-label={`Renombrar ${s.name}`}
              title="Renombrar"
            >
              <Pencil className="h-4 w-4" />
            </button>
            <button
              onClick={(e) => {
                e.stopPropagation();
                setToDelete(s);
              }}
              className="text-muted-foreground opacity-0 transition-opacity hover:text-destructive group-hover:opacity-100"
              aria-label={`Eliminar ${s.name}`}
            >
              <Trash2 className="h-4 w-4" />
            </button>
          </div>
        ))}
        {sessions.length === 0 && (
          <p className="px-3 py-2 text-sm text-muted-foreground">Todavía no hay cuentas.</p>
        )}
      </div>

      <button
        onClick={() => {
          showSettings();
          onNavigate?.();
        }}
        className={cn(
          "mt-1 flex w-full items-center gap-2 rounded-xl px-3 py-2.5 text-sm transition-colors",
          view === "settings" ? "bg-accent font-medium text-accent-foreground" : "text-foreground/70 hover:bg-muted",
        )}
        title="Configuración general de AstraCalls"
      >
        <Settings className="h-4 w-4 shrink-0" />
        Configuración
      </button>

      <ConfirmDialog
        open={!!toDelete}
        onOpenChange={(o) => !o && setToDelete(null)}
        title="¿Eliminar la cuenta?"
        description={toDelete ? `${toDelete.name} se desconectará y se eliminará.` : undefined}
        confirmLabel="Eliminar"
        destructive
        onConfirm={() => {
          if (toDelete) void remove(toDelete.id);
        }}
      />
    </div>
  );
};
