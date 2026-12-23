// Projects: a named folder bound to a machine (spec §1/§2).

import type { CreateProjectRequest, Project, UpdateProjectRequest } from "@guild/wire/rest";

import { request } from "./request";

// ---- Projects (spec §1/§2: a named folder bound to a machine) ----

export type { Project, CreateProjectRequest };

/** The signed-in user's projects (admin: all org projects). */
export async function listProjects(): Promise<Project[] | null> {
  try {
    const v = await request<{ projects?: Project[] }>("GET", "/api/v1/projects");
    return v?.projects ?? [];
  } catch {
    // null = the list could not be read (distinct from an empty list).
    return null;
  }
}

/** Creates a project; throws with the API message (409 = name taken). */
export function createProject(req: CreateProjectRequest): Promise<Project> {
  return request<Project>("POST", "/api/v1/projects", req);
}

/** Renames/updates a project (PUT /projects/{id}). */
export function updateProject(id: string, patch: UpdateProjectRequest): Promise<Project> {
  return request<Project>("PUT", `/api/v1/projects/${encodeURIComponent(id)}`, patch);
}

/** Deletes a project and its workspace Space (owner-only). */
export function deleteProject(id: string): Promise<{ ok: boolean }> {
  return request<{ ok: boolean }>("DELETE", `/api/v1/projects/${encodeURIComponent(id)}`);
}

/** Ensures a project has a linked workspace Space, provisioning one if absent. */
export function ensureProjectSpace(projectId: string): Promise<{ space_id: string }> {
  return request<{ space_id: string }>("POST", `/api/v1/projects/${encodeURIComponent(projectId)}/space`);
}
