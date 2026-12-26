import { request } from './http';
import { ApiError } from './types';

export interface Incident {
  id: string;
  created_at: string;
  severity: number;
  status: 'open' | 'triaging' | 'closed';
  title: string;
  atlas_tactic: string;
  layer: number;
  signal_count: number;
  assigned_to: string | null;
}

export async function fetchIncidents(): Promise<Incident[]> {
  try {
    const data = await request<{ incidents?: Incident[] }>('/api/v1/incidents?limit=200');
    return data.incidents ?? [];
  } catch (error) {
    // Endpoint not yet implemented: the caller falls back to alerts
    if (error instanceof ApiError && error.status === 404) return [];
    throw error;
  }
}

export async function fetchAlertsAsIncidents(): Promise<Incident[]> {
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const data = await request<{ alerts?: any[] }>('/api/v1/alerts?limit=200');
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  return (data.alerts ?? []).map((a: any) => ({
    id: a.id,
    created_at: a.created_at ?? a.timestamp,
    severity: a.severity ?? 2,
    status: a.status ?? 'open',
    title: a.title ?? a.rule_name ?? 'UNTITLED',
    atlas_tactic: a.atlas_tactic ?? 'Discovery',
    layer: a.layer ?? 0,
    signal_count: a.signal_count ?? 1,
    assigned_to: a.assigned_to ?? null,
  }));
}

export function createRule(body: { name: string; yaml: string; severity?: number }): Promise<{ rule_id: string }> {
  return request('/api/v1/rules', { method: 'POST', body });
}
