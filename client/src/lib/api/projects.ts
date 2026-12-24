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

export interface LinkedProjectSpace {
  space_id: string;
  name: string;
  description?: string;
  visibility: string;
  document_count: number;
  can_edit: boolean;
  agent_writable: boolean;
  missing_members_count?: number;
  missing_org_wide?: boolean;
  can_share_space?: boolean;
  created_at: string;
}

/** Lists standalone Spaces linked to a project (strictly filtered by caller Space ACL). */
export async function listProjectSpaces(projectId: string): Promise<LinkedProjectSpace[]> {
  const res = await request<{ spaces?: LinkedProjectSpace[] }>(
    "GET",
    `/api/v1/projects/${encodeURIComponent(projectId)}/spaces`,
  );
  return res?.spaces ?? [];
}

/** Links an accessible standalone Space to a project (strict ACL: does not widen Space sharing). */
export function linkProjectSpace(projectId: string, spaceId: string): Promise<LinkedProjectSpace> {
  return request<LinkedProjectSpace>("POST", `/api/v1/projects/${encodeURIComponent(projectId)}/spaces`, {
    space_id: spaceId,
  });
}

/** Detaches a Space from a project without deleting the Space. */
export function unlinkProjectSpace(projectId: string, spaceId: string): Promise<{ ok: boolean }> {
  return request<{ ok: boolean }>(
    "DELETE",
    `/api/v1/projects/${encodeURIComponent(projectId)}/spaces/${encodeURIComponent(spaceId)}`,
  );
}

/** Additively shares a linked Space with all members/teams of the project (space owner or org admin). */
export function shareSpaceWithProject(projectId: string, spaceId: string): Promise<LinkedProjectSpace> {
  return request<LinkedProjectSpace>(
    "POST",
    `/api/v1/projects/${encodeURIComponent(projectId)}/spaces/${encodeURIComponent(spaceId)}/share-with-project`,
  );
}
