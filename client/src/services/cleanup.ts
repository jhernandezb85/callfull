import { apiGet, apiPut } from "@/lib/api";

// Limpieza automática de números (Configurações → "Limpieza de números").
export type CleanupSettings = {
  orphan_cleanup_enabled: boolean;
  orphan_grace_hours: number;
  orphan_sweep_hours: number;
  orphan_logout: boolean;
};

export const CLEANUP_LIMITS = { graceMin: 24, graceMax: 720, sweepMin: 1, sweepMax: 48 };

export const getCleanupSettings = () => apiGet<CleanupSettings>("/api/settings/cleanup");

export const putCleanupSettings = (body: Partial<CleanupSettings>) =>
  apiPut<CleanupSettings>("/api/settings/cleanup", body);

export type DeletionRecord = {
  id: number;
  sessionId: string;
  name: string;
  jid: string;
  phone: string;
  origin: string;
  detail: string;
  deletedAt: number;
};

export const listDeletions = (limit = 50) =>
  apiGet<{ deletions: DeletionRecord[] }>(`/api/settings/deletions?limit=${limit}`).then((r) => r.deletions ?? []);

export const ORIGIN_LABEL: Record<string, string> = {
  api: "API / panel",
  orphan_cleanup: "Limpieza automática",
  restore_unpaired: "Al reiniciar: sin número vinculado",
  restore_bad_jid: "Al reiniciar: JID ilegible",
  restore_no_device: "Al reiniciar: sin dispositivo guardado",
};
