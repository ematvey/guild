// Projects: a named folder bound to a machine (spec §1/§2).

import type {
  CreateProjectRequest,
  LinkedProjectSpace,
  LocalProjectFolder,
  Project,
  UpdateProjectRequest,
} from "@guild/wire/rest";

import { request } from "./request";

// ---- Projects (spec §1/§2: a named folder bound to a machine) ----

export type { Project, CreateProjectRequest, LinkedProjectSpace, LocalProjectFolder };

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

/** Deletes a project (owner-only). */
export function deleteProject(id: string): Promise<{ ok: boolean }> {
  return request<{ ok: boolean }>("DELETE", `/api/v1/projects/${encodeURIComponent(id)}`);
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

/** Lists local folder links on a project (full data for the owner, stubs for others). */
export async function listProjectLocalFolders(projectId: string): Promise<LocalProjectFolder[]> {
  const res = await request<{ local_folders?: LocalProjectFolder[] }>(
    "GET",
    `/api/v1/projects/${encodeURIComponent(projectId)}/local-folders`,
  );
  return res?.local_folders ?? [];
}

/** Links one of the caller's own approved machine roots to a project. */
export function linkProjectLocalFolder(projectId: string, rootId: string): Promise<LocalProjectFolder> {
  return request<LocalProjectFolder>("POST", `/api/v1/projects/${encodeURIComponent(projectId)}/local-folders`, {
    root_id: rootId,
  });
}

/** Detaches the caller's own local folder from a project. */
export function unlinkProjectLocalFolder(projectId: string, rootId: string): Promise<{ ok: boolean }> {
  return request<{ ok: boolean }>(
    "DELETE",
    `/api/v1/projects/${encodeURIComponent(projectId)}/local-folders/${encodeURIComponent(rootId)}`,
  );
}
