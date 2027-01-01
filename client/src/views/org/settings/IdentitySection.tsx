//! Workspace sign-in and directory management.

import { useCallback, useEffect, useState } from "react";
import {
  Add01Icon,
  AlertCircleIcon,
  ArrowDown01Icon,
  ArrowRight01Icon,
  UserGroupIcon,
  UserMultiple02Icon,
  Cancel01Icon,
  CheckmarkCircle02Icon,
  Copy01Icon,
  Delete02Icon,
  Key01Icon,
  PencilEdit01Icon,
  PlayIcon,
  RefreshIcon,
  ShieldCheckIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { toast } from "sonner";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@guild/ui/components/alert-dialog";
import { Button } from "@guild/ui/components/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@guild/ui/components/dialog";
import { EmptyState } from "@guild/ui/components/empty-state";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { Textarea } from "@guild/ui/components/textarea";
import { PageHeader } from "../../../components/page-header";
import { relativeTime } from "../../../lib/relative-time";
import { serverUrl } from "../../../lib/session";
import { Field } from "../../settings/components/field";
import {
  createAuthProvider,
  createSCIMToken,
  deleteAuthProvider,
  extractOidcConfig,
  extractSamlConfig,
  listAuthProviders,
  listSCIMTokens,
  revokeSCIMToken,
  testAuthProvider,
  updateAuthProvider,
  type AuthProtocol,
  type AuthProvider,
  type AuthProviderInput,
  type AuthProviderTestResult,
  type CreatedSCIMToken,
  type OIDCProviderConfig,
  type SAMLProviderConfig,
  type SCIMToken,
} from "./identity-api";
import { getAdminIdentity, useAdminIdentity } from "./identity-store";
import { FadeText } from "@guild/ui/components/fade-text";
import { Spinner } from "@guild/ui/components/spinner";

type IdentityTab = "providers" | "scim";

export interface IdentitySectionProps {
  detail?: string | null;
  onDetailChange?: (detail: string | null) => void;
  onOpenDirectory?: (section: "users" | "teams") => void;
}

interface ProviderFormState {
  protocol: AuthProtocol;
  name: string;
  slug: string;
  enabled: boolean;
  isDefault: boolean;
  // OIDC fields
  issuer: string;
  clientId: string;
  clientSecret: string;
  scopes: string;
  jwksUrl: string;
  autoRedirect: boolean;
  groupsClaim: string;
  rolesClaim: string;
  oidcAdminRole: string;
  emailClaim: string;
  nameClaim: string;
  pictureClaim: string;
  // SAML 2.0 fields
  idpEntityId: string;
  idpSsoUrl: string;
  idpCertificatePem: string;
  spEntityId: string;
  nameIdFormat: string;
  wantAssertionsSigned: boolean;
  emailAttr: string;
  nameAttr: string;
  givenNameAttr: string;
  familyNameAttr: string;
  pictureAttr: string;
  groupsAttr: string;
  rolesAttr: string;
  samlAdminRole: string;
  titleAttr: string;
  departmentAttr: string;
}

interface ProviderPreset {
  id: string;
  label: string;
  patch: Partial<ProviderFormState>;
}

const DEFAULT_OIDC_SCOPES = "openid email profile offline_access";

function emptyForm(protocol: AuthProtocol = "oidc"): ProviderFormState {
  return {
    protocol,
    name: "",
    slug: "",
    enabled: true,
    isDefault: false,
    issuer: "",
    clientId: "",
    clientSecret: "",
    scopes: DEFAULT_OIDC_SCOPES,
    jwksUrl: "",
    autoRedirect: false,
    groupsClaim: "",
    rolesClaim: "",
    oidcAdminRole: "",
    emailClaim: "",
    nameClaim: "",
    pictureClaim: "",
    idpEntityId: "",
    idpSsoUrl: "",
    idpCertificatePem: "",
    spEntityId: "",
    nameIdFormat: "",
    wantAssertionsSigned: true,
    emailAttr: "",
    nameAttr: "",
    givenNameAttr: "",
    familyNameAttr: "",
    pictureAttr: "",
    groupsAttr: "",
    rolesAttr: "",
    samlAdminRole: "",
    titleAttr: "",
    departmentAttr: "",
  };
}

const PROVIDER_PRESETS: ProviderPreset[] = [
  {
    id: "keycloak-oidc",
    label: "Keycloak (OIDC)",
    patch: {
      protocol: "oidc",
      name: "Keycloak",
      slug: "keycloak",
      scopes: DEFAULT_OIDC_SCOPES,
      groupsClaim: "groups",
      rolesClaim: "realm_access.roles",
      oidcAdminRole: "guild-admin",
      emailClaim: "email",
      nameClaim: "name",
      pictureClaim: "picture",
    },
  },
  {
    id: "okta-oidc",
    label: "Okta (OIDC)",
    patch: {
      protocol: "oidc",
      name: "Okta",
      slug: "okta",
      scopes: "openid email profile offline_access groups",
      groupsClaim: "groups",
      rolesClaim: "groups",
      oidcAdminRole: "guild-admin",
      emailClaim: "email",
      nameClaim: "name",
      pictureClaim: "picture",
    },
  },
  {
    id: "okta-saml",
    label: "Okta (SAML 2.0)",
    patch: {
      protocol: "saml",
      name: "Okta",
      slug: "okta-saml",
      emailAttr: "email",
      nameAttr: "name",
      givenNameAttr: "firstName",
      familyNameAttr: "lastName",
      groupsAttr: "groups",
      rolesAttr: "roles",
      samlAdminRole: "guild-admin",
      titleAttr: "title",
      departmentAttr: "department",
    },
  },
  {
    id: "entra-oidc",
    label: "Microsoft Entra ID (OIDC)",
    patch: {
      protocol: "oidc",
      name: "Microsoft Entra ID",
      slug: "entra-id",
      scopes: DEFAULT_OIDC_SCOPES,
      groupsClaim: "groups",
      rolesClaim: "roles",
      oidcAdminRole: "guild-admin",
      emailClaim: "email",
      nameClaim: "name",
    },
  },
  {
    id: "entra-saml",
    label: "Microsoft Entra ID (SAML 2.0)",
    patch: {
      protocol: "saml",
      name: "Microsoft Entra ID",
      slug: "entra-saml",
      emailAttr: "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress",
      nameAttr: "http://schemas.microsoft.com/identity/claims/displayname",
      givenNameAttr: "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/givenname",
      familyNameAttr: "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/surname",
      groupsAttr: "http://schemas.microsoft.com/ws/2008/06/identity/claims/groups",
      rolesAttr: "http://schemas.microsoft.com/ws/2008/06/identity/claims/role",
      samlAdminRole: "guild-admin",
      titleAttr: "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/jobtitle",
      departmentAttr: "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/department",
    },
  },
  {
    id: "google-oidc",
    label: "Google Workspace (OIDC)",
    patch: {
      protocol: "oidc",
      name: "Google Workspace",
      slug: "google",
      scopes: "openid email profile",
      oidcAdminRole: "guild-admin",
      emailClaim: "email",
      nameClaim: "name",
      pictureClaim: "picture",
    },
  },
  {
    id: "google-saml",
    label: "Google Workspace (SAML 2.0)",
    patch: {
      protocol: "saml",
      name: "Google Workspace",
      slug: "google-saml",
      emailAttr: "email",
      givenNameAttr: "firstName",
      familyNameAttr: "lastName",
      groupsAttr: "groups",
      rolesAttr: "roles",
      samlAdminRole: "guild-admin",
      titleAttr: "title",
      departmentAttr: "department",
    },
  },
  {
    id: "custom-oidc",
    label: "Custom OIDC",
    patch: {
      protocol: "oidc",
      scopes: DEFAULT_OIDC_SCOPES,
    },
  },
  {
    id: "custom-saml",
    label: "Custom SAML 2.0",
    patch: {
      protocol: "saml",
    },
  },
];

function slugifyName(raw: string): string {
  return raw
    .toLowerCase()
    .trim()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 64);
}

function formFromProvider(provider: AuthProvider): ProviderFormState {
  const base = emptyForm(provider.protocol);
  base.name = provider.name;
  base.slug = provider.slug;
  base.enabled = provider.enabled;
  base.isDefault = provider.is_default;
  if (provider.protocol === "oidc") {
    const oc = extractOidcConfig(provider.config);
    base.issuer = oc.issuer ?? "";
    base.clientId = oc.client_id ?? "";
    base.scopes = oc.scopes ?? DEFAULT_OIDC_SCOPES;
    base.jwksUrl = oc.jwks_url ?? "";
    base.autoRedirect = Boolean(oc.auto_redirect);
    base.groupsClaim = oc.groups_claim ?? "";
    base.rolesClaim = oc.roles_claim ?? "";
    base.oidcAdminRole = oc.admin_role ?? "";
    base.emailClaim = oc.email_claim ?? "";
    base.nameClaim = oc.name_claim ?? "";
    base.pictureClaim = oc.picture_claim ?? "";
  } else {
    const sc = extractSamlConfig(provider.config);
    base.idpEntityId = sc.idp_entity_id ?? "";
    base.idpSsoUrl = sc.idp_sso_url ?? "";
    base.idpCertificatePem = sc.idp_certificate_pem ?? "";
    base.spEntityId = sc.sp_entity_id ?? "";
    base.nameIdFormat = sc.name_id_format ?? "";
    base.wantAssertionsSigned = sc.want_assertions_signed ?? true;
    base.emailAttr = sc.email_attr ?? "";
    base.nameAttr = sc.name_attr ?? "";
    base.givenNameAttr = sc.given_name_attr ?? "";
    base.familyNameAttr = sc.family_name_attr ?? "";
    base.pictureAttr = sc.picture_attr ?? "";
    base.groupsAttr = sc.groups_attr ?? "";
    base.rolesAttr = sc.roles_attr ?? "";
    base.samlAdminRole = sc.admin_role ?? "";
    base.titleAttr = sc.title_attr ?? "";
    base.departmentAttr = sc.department_attr ?? "";
  }
  return base;
}

function buildProviderInput(form: ProviderFormState): AuthProviderInput {
  const name = form.name.trim();
  const slug = form.slug.trim().toLowerCase();

  if (form.protocol === "oidc") {
    const config: OIDCProviderConfig = {
      issuer: form.issuer.trim(),
      client_id: form.clientId.trim(),
    };
    if (form.scopes.trim()) config.scopes = form.scopes.trim();
    if (form.jwksUrl.trim()) config.jwks_url = form.jwksUrl.trim();
    if (form.autoRedirect) config.auto_redirect = true;
    if (form.groupsClaim.trim()) config.groups_claim = form.groupsClaim.trim();
    if (form.rolesClaim.trim()) config.roles_claim = form.rolesClaim.trim();
    if (form.oidcAdminRole.trim()) config.admin_role = form.oidcAdminRole.trim();
    if (form.emailClaim.trim()) config.email_claim = form.emailClaim.trim();
    if (form.nameClaim.trim()) config.name_claim = form.nameClaim.trim();
    if (form.pictureClaim.trim()) config.picture_claim = form.pictureClaim.trim();
    const input: AuthProviderInput = {
      name,
      slug,
      protocol: "oidc",
      enabled: form.enabled,
      is_default: form.isDefault,
      config,
    };
    if (form.clientSecret.trim()) {
      input.client_secret = form.clientSecret.trim();
    }
    return input;
  }

  const config: SAMLProviderConfig = {
    idp_entity_id: form.idpEntityId.trim(),
    idp_sso_url: form.idpSsoUrl.trim(),
    idp_certificate_pem: form.idpCertificatePem.trim(),
  };
  if (form.spEntityId.trim()) config.sp_entity_id = form.spEntityId.trim();
  if (form.nameIdFormat.trim()) config.name_id_format = form.nameIdFormat.trim();
  config.want_assertions_signed = form.wantAssertionsSigned;
  if (form.emailAttr.trim()) config.email_attr = form.emailAttr.trim();
  if (form.nameAttr.trim()) config.name_attr = form.nameAttr.trim();
  if (form.givenNameAttr.trim()) config.given_name_attr = form.givenNameAttr.trim();
  if (form.familyNameAttr.trim()) config.family_name_attr = form.familyNameAttr.trim();
  if (form.pictureAttr.trim()) config.picture_attr = form.pictureAttr.trim();
  if (form.groupsAttr.trim()) config.groups_attr = form.groupsAttr.trim();
  if (form.rolesAttr.trim()) config.roles_attr = form.rolesAttr.trim();
  if (form.samlAdminRole.trim()) config.admin_role = form.samlAdminRole.trim();
  if (form.titleAttr.trim()) config.title_attr = form.titleAttr.trim();
  if (form.departmentAttr.trim()) config.department_attr = form.departmentAttr.trim();

  return {
    name,
    slug,
    protocol: "saml",
    enabled: form.enabled,
    is_default: form.isDefault,
    config,
  };
}

async function copyText(text: string, label = "Copied to clipboard") {
  try {
    await navigator.clipboard.writeText(text);
    toast.success(label);
  } catch {
    toast.error("Could not copy to clipboard");
  }
}

function formatDate(iso?: string | null): { label: string; full?: string } {
  if (!iso) return { label: "—" };
  const ms = Date.parse(iso);
  if (Number.isNaN(ms)) return { label: "—" };
  const date = new Date(ms);
  return {
    label: date.toLocaleDateString(undefined, { year: "numeric", month: "short", day: "numeric" }),
    full: date.toLocaleString(),
  };
}

function formatLastUsed(iso?: string | null): { label: string; full?: string } {
  if (!iso) return { label: "Never used" };
  const ms = Date.parse(iso);
  if (Number.isNaN(ms)) return { label: "Never used" };
  return {
    label: relativeTime(iso) || formatDate(iso).label,
    full: new Date(ms).toLocaleString(),
  };
}

function scimTokenStatus(token: SCIMToken): "active" | "revoked" | "expired" {
  if (token.revoked_at) return "revoked";
  if (token.expires_at) {
    const ms = Date.parse(token.expires_at);
    if (!Number.isNaN(ms) && ms <= Date.now()) return "expired";
  }
  return "active";
}

function SwitchControl({
  checked,
  disabled,
  label,
  onChange,
}: {
  checked: boolean;
  disabled?: boolean;
  label: string;
  onChange: (checked: boolean) => void;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      disabled={disabled}
      onClick={() => onChange(!checked)}
      className={`relative inline-flex h-5 w-9 shrink-0 cursor-pointer items-center rounded-full border border-transparent transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring/60 focus-visible:ring-offset-1 focus-visible:ring-offset-background disabled:cursor-not-allowed disabled:opacity-50 ${
        checked ? "bg-primary" : "bg-input"
      }`}
    >
      <span
        aria-hidden="true"
        className={`pointer-events-none block size-4 rounded-full shadow-sm transition-transform ${
          checked ? "translate-x-4 bg-primary-foreground" : "translate-x-0.5 bg-background dark:bg-foreground/85"
        }`}
      />
    </button>
  );
}

function CopyableEndpoint({ label, url }: { label: string; url: string }) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border border-border bg-muted/30 px-3 py-1.5 text-sm">
      <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-2 gap-y-0.5">
        <span className="shrink-0 font-medium text-muted-foreground">{label}</span>
        <code className="min-w-0 break-all font-mono text-sm text-foreground">{url}</code>
      </div>
      <Button
        type="button"
        variant="ghost"
        size="sm"
        className="h-6 shrink-0 px-2 text-sm"
        aria-label={`Copy ${label}`}
        onClick={() => void copyText(url, `${label} copied`)}
      >
        <Icon icon={Copy01Icon} className="size-3" />
        Copy
      </Button>
    </div>
  );
}

function TestResultBanner({ result }: { result: AuthProviderTestResult }) {
  const details = result.details ?? {};
  const highlights: { label: string; value: string }[] = [];
  if (typeof details.issuer === "string" && details.issuer) {
    highlights.push({ label: "Issuer", value: details.issuer });
  }
  if (typeof details.jwks_key_count === "number") {
    highlights.push({ label: "JWKS keys", value: String(details.jwks_key_count) });
  }
  if (typeof details.certificate_subject === "string" && details.certificate_subject) {
    highlights.push({ label: "Certificate", value: details.certificate_subject });
  }
  if (typeof details.certificate_not_after === "string" && details.certificate_not_after) {
    highlights.push({ label: "Valid until", value: formatDate(details.certificate_not_after).label });
  }

  return (
    <div
      role={result.ok ? "status" : "alert"}
      className={`rounded-md border px-3 py-2.5 text-sm ${
        result.ok
          ? "border-emerald-500/30 bg-emerald-500/5 text-emerald-700 dark:text-emerald-300"
          : "border-destructive/30 bg-destructive/5 text-destructive"
      }`}
    >
      <div className="flex items-start gap-2">
        {result.ok ? (
          <Icon icon={CheckmarkCircle02Icon} className="mt-0.5 size-3.5 shrink-0" />
        ) : (
          <Icon icon={AlertCircleIcon} className="mt-0.5 size-3.5 shrink-0" />
        )}
        <div className="min-w-0 space-y-1">
          <p className="font-medium">{result.message}</p>
          {highlights.length > 0 && (
            <div className="flex flex-wrap gap-x-4 gap-y-0.5 text-sm opacity-90">
              {highlights.map((item) => (
                <span key={item.label}>
                  <span className="font-medium">{item.label}:</span> <code className="font-mono">{item.value}</code>
                </span>
              ))}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}

export default function IdentitySection(props: IdentitySectionProps = {}) {
  const { directory } = useAdminIdentity();
  if (!directory) return <ExternalIdentitySection {...props} />;

  const destinations = [
    {
      id: "users",
      label: "Users",
      icon: UserMultiple02Icon,
      count: directory.users.length,
      description: "Accounts, passwords and administrator access",
    },
    {
      id: "teams",
      label: "Teams",
      icon: UserGroupIcon,
      count: directory.teams.length,
      description: "Memberships and shared access",
    },
  ] as const;
  return (
    <section>
      <PageHeader
        title="Identity & Provisioning"
        description="Members sign in with an email address and password managed by Guild."
      />
      <nav aria-label="Guild directory" className="divide-y divide-border/50">
        {destinations.map(({ id, label, icon, count, description }) => (
          <div key={id} className="py-1">
            <a
              href={`/org/${id}`}
              onClick={(event) => {
                if (
                  !props.onOpenDirectory ||
                  event.metaKey ||
                  event.ctrlKey ||
                  event.shiftKey ||
                  event.altKey ||
                  event.button !== 0
                )
                  return;
                event.preventDefault();
                props.onOpenDirectory(id);
              }}
              className="flex w-full items-center gap-3 rounded-md px-2 py-3 text-left text-sm hover:bg-muted/50"
            >
              <Icon icon={icon} className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
              <span className="min-w-0 flex-1">
                <span className="block font-medium">{label}</span>
                <span className="block text-muted-foreground">{description}</span>
              </span>
              <span className="shrink-0 tabular-nums text-muted-foreground">{count}</span>
              <Icon icon={ArrowRight01Icon} className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            </a>
          </div>
        ))}
      </nav>
    </section>
  );
}

function ExternalIdentitySection({ detail = null, onDetailChange }: IdentitySectionProps) {
  const [localTab, setLocalTab] = useState<IdentityTab>(() => (detail === "scim" ? "scim" : "providers"));
  const activeTab: IdentityTab = onDetailChange ? (detail === "scim" ? "scim" : "providers") : localTab;

  useEffect(() => {
    if (!onDetailChange) {
      setLocalTab(detail === "scim" ? "scim" : "providers");
    }
  }, [detail, onDetailChange]);

  const selectTab = (tab: IdentityTab) => {
    if (onDetailChange) {
      onDetailChange(tab === "scim" ? "scim" : null);
    } else {
      setLocalTab(tab);
    }
  };

  // Live WS-pushed identity state (authoritative when connected in Control Center).
  const liveIdentity = useAdminIdentity();

  // Providers fallback state (used only before first WS push / in standalone tests).
  const [fallbackProviders, setFallbackProviders] = useState<AuthProvider[] | null>(null);
  const [providersError, setProvidersError] = useState<string | null>(null);
  const [dialogOpen, setDialogOpen] = useState(false);
  const [editingProvider, setEditingProvider] = useState<AuthProvider | null>(null);
  const [form, setForm] = useState<ProviderFormState>(() => emptyForm("oidc"));
  const [slugTouched, setSlugTouched] = useState(false);
  const [selectedPreset, setSelectedPreset] = useState<string | null>(null);
  const [savingProvider, setSavingProvider] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<AuthProvider | null>(null);
  const [deletingProvider, setDeletingProvider] = useState(false);
  const [testingId, setTestingId] = useState<string | null>(null);
  const [testResults, setTestResults] = useState<Record<string, AuthProviderTestResult>>({});

  // SCIM fallback state
  const [fallbackScimTokens, setFallbackScimTokens] = useState<SCIMToken[] | null>(null);
  const [fallbackScimBaseUrl, setFallbackScimBaseUrl] = useState("");
  const [scimError, setScimError] = useState<string | null>(null);
  const [tokenName, setTokenName] = useState("");
  const [tokenExpiryDays, setTokenExpiryDays] = useState("");
  const [creatingToken, setCreatingToken] = useState(false);
  const [tokenFormError, setTokenFormError] = useState<string | null>(null);
  const [createdToken, setCreatedToken] = useState<CreatedSCIMToken | null>(null);
  const [revokeTarget, setRevokeTarget] = useState<SCIMToken | null>(null);
  const [revokingToken, setRevokingToken] = useState(false);

  const origin = serverUrl().replace(/\/$/, "");

  const providers: AuthProvider[] | null = liveIdentity.fromSocket ? liveIdentity.providers : fallbackProviders;
  const scimTokens: SCIMToken[] | null = liveIdentity.fromSocket ? liveIdentity.scimTokens : fallbackScimTokens;
  const scimBaseUrl =
    liveIdentity.fromSocket && liveIdentity.scimBaseUrl ? liveIdentity.scimBaseUrl : fallbackScimBaseUrl;

  const loadProviders = useCallback(async () => {
    try {
      const res = await listAuthProviders();
      setFallbackProviders(res.providers ?? []);
      setProvidersError(null);
    } catch (e) {
      setFallbackProviders((prev) => prev ?? []);
      setProvidersError(e instanceof Error ? e.message : String(e));
    }
  }, []);

  const loadScimTokens = useCallback(async () => {
    try {
      const res = await listSCIMTokens();
      setFallbackScimTokens(res.tokens ?? []);
      setFallbackScimBaseUrl(res.scim_base_url || `${origin}/scim/v2`);
      setScimError(null);
    } catch (e) {
      setFallbackScimTokens((prev) => prev ?? []);
      setFallbackScimBaseUrl((prev) => prev || `${origin}/scim/v2`);
      setScimError(e instanceof Error ? e.message : String(e));
    }
  }, [origin]);

  useEffect(() => {
    if (liveIdentity.fromSocket) {
      setProvidersError(null);
      setScimError(null);
      return;
    }
    void loadProviders();
    void loadScimTokens();
  }, [liveIdentity.fromSocket, loadProviders, loadScimTokens]);

  const openAddProvider = () => {
    setEditingProvider(null);
    setForm(emptyForm("oidc"));
    setSlugTouched(false);
    setSelectedPreset(null);
    setFormError(null);
    setDialogOpen(true);
  };

  const openEditProvider = (provider: AuthProvider) => {
    if (provider.source === "env") return;
    setEditingProvider(provider);
    setForm(formFromProvider(provider));
    setSlugTouched(true);
    setSelectedPreset(null);
    setFormError(null);
    setDialogOpen(true);
  };

  const applyPreset = (preset: ProviderPreset) => {
    const protocol = preset.patch.protocol ?? "oidc";
    const next = { ...emptyForm(protocol), ...preset.patch };
    setForm(next);
    setSlugTouched(Boolean(preset.patch.slug));
    setSelectedPreset(preset.id);
    setFormError(null);
  };

  const handleNameChange = (value: string) => {
    setForm((prev) => ({
      ...prev,
      name: value,
      slug: !editingProvider && !slugTouched ? slugifyName(value) : prev.slug,
    }));
  };

  const handleSaveProvider = async (event: React.FormEvent) => {
    event.preventDefault();
    if (savingProvider) return;

    const name = form.name.trim();
    const slug = form.slug.trim().toLowerCase();
    if (!name) {
      setFormError("Display name is required.");
      return;
    }
    if (!slug) {
      setFormError("Slug is required.");
      return;
    }
    if (form.protocol === "oidc") {
      if (!form.issuer.trim()) {
        setFormError("OIDC issuer URL is required.");
        return;
      }
      if (!form.clientId.trim()) {
        setFormError("OIDC client ID is required.");
        return;
      }
    } else {
      if (!form.idpEntityId.trim()) {
        setFormError("IdP Entity ID is required.");
        return;
      }
      if (!form.idpSsoUrl.trim()) {
        setFormError("IdP SSO URL is required.");
        return;
      }
      if (!form.idpCertificatePem.trim()) {
        setFormError("IdP X.509 certificate PEM is required.");
        return;
      }
    }

    setSavingProvider(true);
    setFormError(null);
    try {
      const payload = buildProviderInput(form);
      if (editingProvider) {
        await updateAuthProvider(editingProvider.id, payload);
        toast.success(`Updated provider ${name}`);
      } else {
        await createAuthProvider(payload);
        toast.success(`Created provider ${name}`);
      }
      setDialogOpen(false);
      if (!getAdminIdentity().fromSocket) {
        await loadProviders();
      }
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      setFormError(msg);
      toast.error(editingProvider ? "Could not update provider" : "Could not create provider", { description: msg });
    } finally {
      setSavingProvider(false);
    }
  };

  const handleTestProvider = async (provider: AuthProvider) => {
    setTestingId(provider.id);
    try {
      const result = await testAuthProvider(provider.id);
      setTestResults((prev) => ({ ...prev, [provider.id]: result }));
      if (result.ok) {
        toast.success(`${provider.name}: ${result.message}`);
      } else {
        toast.error(`${provider.name} check failed`, { description: result.message });
      }
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      setTestResults((prev) => ({
        ...prev,
        [provider.id]: { ok: false, protocol: provider.protocol, message: msg },
      }));
      toast.error(`Could not test ${provider.name}`, { description: msg });
    } finally {
      setTestingId(null);
    }
  };

  const confirmDeleteProvider = async () => {
    if (!deleteTarget || deletingProvider) return;
    setDeletingProvider(true);
    try {
      await deleteAuthProvider(deleteTarget.id);
      toast.success(`Deleted provider ${deleteTarget.name}`);
      setTestResults((prev) => {
        const next = { ...prev };
        delete next[deleteTarget.id];
        return next;
      });
      setDeleteTarget(null);
      if (!getAdminIdentity().fromSocket) {
        await loadProviders();
      }
    } catch (e) {
      toast.error("Could not delete provider", { description: e instanceof Error ? e.message : String(e) });
    } finally {
      setDeletingProvider(false);
    }
  };

  const handleCreateScimToken = async (event: React.FormEvent) => {
    event.preventDefault();
    if (creatingToken) return;
    const trimmedName = tokenName.trim();
    if (!trimmedName) {
      setTokenFormError("Token name is required.");
      return;
    }
    let expiresInDays: number | undefined;
    if (tokenExpiryDays.trim()) {
      const parsed = Number.parseInt(tokenExpiryDays.trim(), 10);
      if (!Number.isFinite(parsed) || parsed <= 0) {
        setTokenFormError("Expiry must be a positive number of days.");
        return;
      }
      expiresInDays = parsed;
    }

    setCreatingToken(true);
    setTokenFormError(null);
    try {
      const res = await createSCIMToken({
        name: trimmedName,
        ...(expiresInDays !== undefined ? { expires_in_days: expiresInDays } : {}),
      });
      setCreatedToken(res.token);
      if (res.scim_base_url) setFallbackScimBaseUrl(res.scim_base_url);
      setTokenName("");
      setTokenExpiryDays("");
      toast.success("SCIM bearer token created");
      if (!getAdminIdentity().fromSocket) {
        await loadScimTokens();
      }
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e);
      setTokenFormError(msg);
      toast.error("Could not create SCIM token", { description: msg });
    } finally {
      setCreatingToken(false);
    }
  };

  const confirmRevokeToken = async () => {
    if (!revokeTarget || revokingToken) return;
    setRevokingToken(true);
    try {
      await revokeSCIMToken(revokeTarget.id);
      toast.success(`Revoked SCIM token “${revokeTarget.name}”`);
      setRevokeTarget(null);
      if (!getAdminIdentity().fromSocket) {
        await loadScimTokens();
      }
    } catch (e) {
      toast.error("Could not revoke SCIM token", { description: e instanceof Error ? e.message : String(e) });
    } finally {
      setRevokingToken(false);
    }
  };

  const oidcCallbackUrl = `${origin}/api/v1/auth/oidc/callback`;
  const samlAcsUrl = `${origin}/api/v1/auth/saml/acs`;
  const effectiveScimUrl = scimBaseUrl || `${origin}/scim/v2`;

  return (
    <div className="space-y-6">
      <PageHeader
        title="Identity & Provisioning"
        description="Configure OIDC 1.0 and SAML 2.0 single sign-on providers and SCIM 2.0 directory provisioning."
        tabs={
          <div role="tablist" aria-label="Identity and provisioning sections" className="mt-2 flex items-center gap-1">
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === "providers"}
              onClick={() => selectTab("providers")}
              className={`rounded-md px-3 py-1.5 text-sm font-medium transition-colors ${
                activeTab === "providers"
                  ? "bg-accent text-foreground"
                  : "text-muted-foreground hover:bg-accent/50 hover:text-foreground"
              }`}
            >
              Authentication Providers
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === "scim"}
              onClick={() => selectTab("scim")}
              className={`rounded-md px-3 py-1.5 text-sm font-medium transition-colors ${
                activeTab === "scim"
                  ? "bg-accent text-foreground"
                  : "text-muted-foreground hover:bg-accent/50 hover:text-foreground"
              }`}
            >
              SCIM 2.0 Provisioning
            </button>
          </div>
        }
      />

      {activeTab === "providers" && (
        <section role="tabpanel" aria-label="Authentication Providers" className="max-w-4xl space-y-4">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div>
              <h2 className="text-sm font-semibold">Single Sign-On Providers</h2>
              <p className="mt-0.5 text-sm text-muted-foreground">
                Configure one or more OIDC 1.0 or SAML 2.0 identity providers for workspace sign-in.
              </p>
            </div>
            <Button type="button" size="sm" onClick={openAddProvider}>
              <Icon icon={Add01Icon} className="size-4" />
              Add provider
            </Button>
          </div>

          {providersError && (
            <div
              role="alert"
              className="flex items-start gap-2 rounded-lg border border-destructive/30 bg-destructive/5 px-4 py-3 text-sm text-destructive"
            >
              <Icon icon={AlertCircleIcon} className="mt-0.5 size-4 shrink-0" />
              <span>{providersError}</span>
            </div>
          )}

          {providers === null ? (
            <div className="min-w-0 rounded-xl border border-border bg-card p-4">
              <SkeletonRows rows={3} />
            </div>
          ) : providers.length === 0 ? (
            <div className="min-w-0 rounded-xl border border-border bg-card p-6">
              <EmptyState
                icon={ShieldCheckIcon}
                title="No identity providers configured"
                hint="Add an OIDC 1.0 or SAML 2.0 provider so organization members can sign in with SSO."
                action={
                  <Button type="button" size="sm" onClick={openAddProvider}>
                    <Icon icon={Add01Icon} className="size-4" />
                    Add provider
                  </Button>
                }
              />
            </div>
          ) : (
            <div className="space-y-3">
              {providers.map((provider) => {
                const isEnv = provider.source === "env";
                const isSaml = provider.protocol === "saml";
                const oidcCfg = !isSaml ? extractOidcConfig(provider.config) : null;
                const samlCfg = isSaml ? extractSamlConfig(provider.config) : null;
                const testResult = testResults[provider.id];
                const samlMetadataUrl = `${origin}/api/v1/auth/saml/metadata?provider=${encodeURIComponent(provider.slug)}`;

                return (
                  <article
                    key={provider.id}
                    className="min-w-0 space-y-3.5 rounded-xl border border-border bg-card p-4 sm:p-5"
                  >
                    <div className="flex flex-wrap items-start justify-between gap-3">
                      <div className="min-w-0 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <h3 className="text-sm font-semibold text-foreground">{provider.name}</h3>
                          <code className="font-mono text-xs text-foreground">{provider.slug}</code>
                          <span aria-hidden="true" className="text-muted-foreground">
                            ·
                          </span>
                          <span className="text-sm text-muted-foreground">{isSaml ? "SAML 2.0" : "OIDC"}</span>
                          {provider.is_default && (
                            <>
                              <span aria-hidden="true" className="text-muted-foreground">
                                ·
                              </span>
                              <span className="text-sm font-medium text-foreground">Default</span>
                            </>
                          )}
                          <span aria-hidden="true" className="text-muted-foreground">
                            ·
                          </span>
                          <span
                            className={
                              provider.enabled
                                ? "text-sm font-medium text-emerald-700 dark:text-emerald-300"
                                : "text-sm text-muted-foreground"
                            }
                          >
                            {provider.enabled ? "Enabled" : "Disabled"}
                          </span>
                          {isEnv && (
                            <>
                              <span aria-hidden="true" className="text-muted-foreground">
                                ·
                              </span>
                              <span className="text-sm font-medium text-amber-700 dark:text-amber-300">
                                Environment
                              </span>
                            </>
                          )}
                        </div>
                        <div className="flex flex-wrap gap-x-4 gap-y-1 text-sm text-muted-foreground">
                          {oidcCfg?.issuer && (
                            <FadeText>
                              Issuer: <code className="font-mono text-foreground/85">{oidcCfg.issuer}</code>
                            </FadeText>
                          )}
                          {oidcCfg?.client_id && (
                            <span>
                              Client ID: <code className="font-mono text-foreground/85">{oidcCfg.client_id}</code>
                            </span>
                          )}
                          {samlCfg?.idp_entity_id && (
                            <FadeText>
                              IdP Entity ID:{" "}
                              <code className="font-mono text-foreground/85">{samlCfg.idp_entity_id}</code>
                            </FadeText>
                          )}
                          {samlCfg?.idp_sso_url && (
                            <FadeText>
                              SSO URL: <code className="font-mono text-foreground/85">{samlCfg.idp_sso_url}</code>
                            </FadeText>
                          )}
                        </div>
                        {isEnv && (
                          <p className="text-sm text-muted-foreground">
                            Read-only environment configuration. Add a database provider to customize or override it.
                          </p>
                        )}
                      </div>

                      <div className="flex shrink-0 flex-wrap items-center gap-1.5">
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          disabled={testingId === provider.id}
                          onClick={() => void handleTestProvider(provider)}
                        >
                          {testingId === provider.id ? (
                            <Spinner className="size-3.5" />
                          ) : (
                            <Icon icon={PlayIcon} className="size-3.5" />
                          )}
                          Test
                        </Button>
                        {!isEnv && (
                          <>
                            <Button
                              type="button"
                              variant="outline"
                              size="sm"
                              aria-label={`Edit ${provider.name}`}
                              onClick={() => openEditProvider(provider)}
                            >
                              <Icon icon={PencilEdit01Icon} className="size-3.5" />
                              Edit
                            </Button>
                            <Button
                              type="button"
                              variant="ghost"
                              size="sm"
                              className="text-destructive hover:text-destructive"
                              aria-label={`Delete ${provider.name}`}
                              onClick={() => setDeleteTarget(provider)}
                            >
                              <Icon icon={Delete02Icon} className="size-3.5" />
                              Delete
                            </Button>
                          </>
                        )}
                      </div>
                    </div>

                    <div className="space-y-1.5">
                      {isSaml ? (
                        <>
                          <CopyableEndpoint label="ACS URL" url={samlAcsUrl} />
                          <CopyableEndpoint label="SP Metadata XML URL" url={samlMetadataUrl} />
                        </>
                      ) : (
                        <CopyableEndpoint label="Callback URL" url={oidcCallbackUrl} />
                      )}
                    </div>

                    {testResult && <TestResultBanner result={testResult} />}
                  </article>
                );
              })}
            </div>
          )}
        </section>
      )}

      {activeTab === "scim" && (
        <section role="tabpanel" aria-label="SCIM 2.0 Provisioning" className="max-w-4xl space-y-5">
          <div className="min-w-0 space-y-3 rounded-xl border border-border bg-card p-4 sm:p-5">
            <div className="flex flex-wrap items-start justify-between gap-2">
              <div>
                <h2 className="flex items-center gap-2 text-sm font-semibold">
                  <Icon icon={RefreshIcon} className="size-4 text-muted-foreground" /> SCIM 2.0 Endpoint
                </h2>
                <p className="mt-1 text-sm text-muted-foreground">
                  Connect Okta, Microsoft Entra ID, Google Workspace, or Keycloak SCIM 2.0 to automatically
                  pre-provision users, profile details, groups, and instant offboarding.
                </p>
              </div>
            </div>
            <CopyableEndpoint label="SCIM Base URL" url={effectiveScimUrl} />
          </div>

          <form
            onSubmit={(e) => void handleCreateScimToken(e)}
            className="min-w-0 space-y-4 rounded-xl border border-border bg-card p-4 sm:p-5"
          >
            <div>
              <h2 className="flex items-center gap-2 text-sm font-semibold">
                <Icon icon={Key01Icon} className="size-4 text-muted-foreground" /> Create SCIM Bearer Token
              </h2>
              <p className="mt-1 text-sm text-muted-foreground">
                Paste the generated bearer token into your identity provider&apos;s SCIM 2.0 provisioning integration.
              </p>
            </div>
            <div className="grid gap-3 sm:grid-cols-3">
              <Field label="Token name" className="sm:col-span-2">
                <Input
                  value={tokenName}
                  onChange={(e) => setTokenName(e.target.value)}
                  placeholder="Okta SCIM provisioning"
                />
              </Field>
              <Field label="Expires in days (optional)" hint="Leave blank for no expiration.">
                <Input
                  type="number"
                  min={1}
                  value={tokenExpiryDays}
                  onChange={(e) => setTokenExpiryDays(e.target.value)}
                  placeholder="Never"
                />
              </Field>
            </div>
            {tokenFormError && (
              <p role="alert" className="text-sm text-destructive">
                {tokenFormError}
              </p>
            )}
            <div className="flex justify-end">
              <Button type="submit" size="sm" disabled={creatingToken}>
                {creatingToken ? <Spinner className="size-3.5" /> : <Icon icon={Add01Icon} className="size-3.5" />}
                {creatingToken ? "Creating…" : "Create token"}
              </Button>
            </div>
          </form>

          {createdToken && (
            <div role="status" className="space-y-3 rounded-lg border border-amber-500/40 bg-amber-500/10 p-4 text-sm">
              <div className="flex items-start justify-between gap-2">
                <div>
                  <h3 className="font-semibold text-foreground">SCIM bearer token created: {createdToken.name}</h3>
                  <p className="mt-0.5 text-sm text-muted-foreground">
                    Copy this token now — for security, it will not be shown again once you dismiss this box.
                  </p>
                </div>
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  aria-label="Dismiss created token"
                  onClick={() => setCreatedToken(null)}
                >
                  <Icon icon={Cancel01Icon} className="size-4" />
                </Button>
              </div>
              <div className="flex flex-wrap items-center gap-2">
                <code className="min-w-0 flex-1 select-all break-all rounded-md border border-border bg-background px-3 py-2 font-mono text-sm text-foreground">
                  {createdToken.token}
                </code>
                <Button type="button" size="sm" onClick={() => void copyText(createdToken.token, "SCIM token copied")}>
                  <Icon icon={Copy01Icon} className="size-3.5" />
                  Copy token
                </Button>
              </div>
            </div>
          )}

          <div className="min-w-0 space-y-3 rounded-xl border border-border bg-card p-4 sm:p-5">
            <div>
              <h2 className="text-sm font-semibold">SCIM Bearer Tokens</h2>
              <p className="mt-0.5 text-sm text-muted-foreground">
                Active tokens authenticate requests against <code className="font-mono">/scim/v2/*</code>.
              </p>
            </div>

            {scimError && (
              <p role="alert" className="text-sm text-destructive">
                {scimError}
              </p>
            )}

            {scimTokens === null ? (
              <SkeletonRows rows={3} />
            ) : scimTokens.length === 0 ? (
              <EmptyState
                icon={Key01Icon}
                title="No SCIM tokens yet"
                hint="Create a SCIM bearer token above to connect your directory."
              />
            ) : (
              <div className="divide-y divide-border rounded-md border border-border">
                {scimTokens.map((token) => {
                  const status = scimTokenStatus(token);
                  const created = formatDate(token.created_at);
                  const lastUsed = formatLastUsed(token.last_used_at);
                  const expires = token.expires_at ? formatDate(token.expires_at) : null;

                  return (
                    <div
                      key={token.id}
                      className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-3 text-sm"
                    >
                      <div className="min-w-0 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <span className="font-medium text-foreground">{token.name}</span>
                          <code className="font-mono text-xs text-foreground">{token.token_prefix}</code>
                          <span aria-hidden="true" className="text-muted-foreground">
                            ·
                          </span>
                          {status === "active" ? (
                            <span className="text-sm font-medium text-emerald-700 dark:text-emerald-300">Active</span>
                          ) : status === "revoked" ? (
                            <span className="text-sm text-muted-foreground">Revoked</span>
                          ) : (
                            <span className="text-sm font-medium text-amber-700 dark:text-amber-300">Expired</span>
                          )}
                        </div>
                        <div className="flex flex-wrap gap-x-3 gap-y-0.5 text-muted-foreground">
                          <span title={created.full}>Created {created.label}</span>
                          <span title={lastUsed.full}>Last used: {lastUsed.label}</span>
                          {expires && <span title={expires.full}>Expires {expires.label}</span>}
                        </div>
                      </div>

                      {status !== "revoked" && (
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="text-destructive hover:text-destructive"
                          aria-label={`Revoke ${token.name}`}
                          onClick={() => setRevokeTarget(token)}
                        >
                          Revoke
                        </Button>
                      )}
                    </div>
                  );
                })}
              </div>
            )}
          </div>
        </section>
      )}

      {/* Add / Edit Provider Dialog */}
      <Dialog open={dialogOpen} onOpenChange={setDialogOpen}>
        <DialogContent data-scrollable className="max-h-[85vh] overflow-y-auto sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>{editingProvider ? `Edit ${editingProvider.name}` : "Add identity provider"}</DialogTitle>
            <DialogDescription>
              Configure an upstream OIDC 1.0 or SAML 2.0 identity provider for workspace authentication.
            </DialogDescription>
          </DialogHeader>

          <form onSubmit={(e) => void handleSaveProvider(e)} className="space-y-5">
            {!editingProvider && (
              <div className="space-y-2">
                <p className="text-sm font-medium text-muted-foreground">Quick-start presets</p>
                <div className="flex flex-wrap gap-1.5">
                  {PROVIDER_PRESETS.map((preset) => (
                    <Button
                      key={preset.id}
                      type="button"
                      size="sm"
                      variant={selectedPreset === preset.id ? "default" : "outline"}
                      className="h-7 px-2.5 text-sm"
                      onClick={() => applyPreset(preset)}
                    >
                      {preset.label}
                    </Button>
                  ))}
                </div>
              </div>
            )}

            <div className="grid gap-3 sm:grid-cols-2">
              <Field label="Protocol">
                <div role="group" aria-label="Protocol" className="grid grid-cols-2 gap-1.5">
                  <Button
                    type="button"
                    size="sm"
                    variant={form.protocol === "oidc" ? "default" : "outline"}
                    disabled={Boolean(editingProvider)}
                    onClick={() => setForm((prev) => ({ ...prev, protocol: "oidc" }))}
                  >
                    OIDC 1.0
                  </Button>
                  <Button
                    type="button"
                    size="sm"
                    variant={form.protocol === "saml" ? "default" : "outline"}
                    disabled={Boolean(editingProvider)}
                    onClick={() => setForm((prev) => ({ ...prev, protocol: "saml" }))}
                  >
                    SAML 2.0
                  </Button>
                </div>
              </Field>
              <Field label="Status">
                <div className="flex min-h-9 flex-wrap items-center gap-4 text-sm">
                  <label className="flex cursor-pointer items-center gap-2">
                    <SwitchControl
                      checked={form.enabled}
                      label="Provider enabled"
                      onChange={(enabled) => setForm((prev) => ({ ...prev, enabled }))}
                    />
                    <span>Enabled</span>
                  </label>
                  <label className="flex cursor-pointer items-center gap-2">
                    <SwitchControl
                      checked={form.isDefault}
                      label="Default provider"
                      onChange={(isDefault) => setForm((prev) => ({ ...prev, isDefault }))}
                    />
                    <span>Default</span>
                  </label>
                </div>
              </Field>
            </div>

            <div className="grid gap-3 sm:grid-cols-2">
              <Field label="Display name">
                <Input value={form.name} placeholder="Okta" onChange={(e) => handleNameChange(e.target.value)} />
              </Field>
              <Field label="Slug" hint="Lowercase letters, digits, and hyphens.">
                <Input
                  value={form.slug}
                  placeholder="okta"
                  onChange={(e) => {
                    setSlugTouched(true);
                    setForm((prev) => ({ ...prev, slug: e.target.value }));
                  }}
                />
              </Field>
            </div>

            {form.protocol === "oidc" ? (
              <div className="space-y-4">
                <Field label="Issuer URL" hint="Discovery URL base (without /.well-known/openid-configuration).">
                  <Input
                    value={form.issuer}
                    placeholder="https://example.okta.com/oauth2/default"
                    onChange={(e) => setForm((prev) => ({ ...prev, issuer: e.target.value }))}
                  />
                </Field>

                <div className="grid gap-3 sm:grid-cols-2">
                  <Field label="Client ID">
                    <Input
                      value={form.clientId}
                      placeholder="guild-client-id"
                      onChange={(e) => setForm((prev) => ({ ...prev, clientId: e.target.value }))}
                    />
                  </Field>
                  <Field
                    label="Client secret"
                    hint={
                      editingProvider?.has_secret
                        ? "Leave blank to keep existing client secret."
                        : "Optional for public PKCE clients."
                    }
                  >
                    <Input
                      type="password"
                      value={form.clientSecret}
                      placeholder={editingProvider?.has_secret ? "Leave blank to keep existing secret" : "••••••••"}
                      onChange={(e) => setForm((prev) => ({ ...prev, clientSecret: e.target.value }))}
                    />
                  </Field>
                </div>

                <Field label="Scopes">
                  <Input
                    value={form.scopes}
                    placeholder={DEFAULT_OIDC_SCOPES}
                    onChange={(e) => setForm((prev) => ({ ...prev, scopes: e.target.value }))}
                  />
                </Field>

                <details className="rounded-md border border-border bg-muted/20 px-3.5 py-2.5">
                  <summary className="flex cursor-pointer list-none items-center justify-between text-sm font-medium text-foreground">
                    <span>Claim Mappings &amp; Advanced</span>
                    <Icon icon={ArrowDown01Icon} className="size-3.5 text-muted-foreground" />
                  </summary>
                  <div className="mt-3 grid gap-3 sm:grid-cols-2">
                    <Field label="Groups claim">
                      <Input
                        value={form.groupsClaim}
                        placeholder="groups"
                        onChange={(e) => setForm((prev) => ({ ...prev, groupsClaim: e.target.value }))}
                      />
                    </Field>
                    <Field label="Roles claim">
                      <Input
                        value={form.rolesClaim}
                        placeholder="realm_access.roles"
                        onChange={(e) => setForm((prev) => ({ ...prev, rolesClaim: e.target.value }))}
                      />
                    </Field>
                    <Field label="Admin role">
                      <Input
                        value={form.oidcAdminRole}
                        placeholder="guild-admin"
                        onChange={(e) => setForm((prev) => ({ ...prev, oidcAdminRole: e.target.value }))}
                      />
                    </Field>
                    <Field label="Email claim">
                      <Input
                        value={form.emailClaim}
                        placeholder="email"
                        onChange={(e) => setForm((prev) => ({ ...prev, emailClaim: e.target.value }))}
                      />
                    </Field>
                    <Field label="Name claim">
                      <Input
                        value={form.nameClaim}
                        placeholder="name"
                        onChange={(e) => setForm((prev) => ({ ...prev, nameClaim: e.target.value }))}
                      />
                    </Field>
                    <Field label="Picture claim">
                      <Input
                        value={form.pictureClaim}
                        placeholder="picture"
                        onChange={(e) => setForm((prev) => ({ ...prev, pictureClaim: e.target.value }))}
                      />
                    </Field>
                    <Field
                      label="JWKS URL (optional)"
                      hint="Optional override for the discovered OIDC jwks_uri."
                      className="sm:col-span-2"
                    >
                      <Input
                        value={form.jwksUrl}
                        placeholder="https://example.okta.com/oauth2/default/v1/keys"
                        onChange={(e) => setForm((prev) => ({ ...prev, jwksUrl: e.target.value }))}
                      />
                    </Field>
                    <Field
                      label="Auto-redirect"
                      hint="Automatically redirect unauthenticated users to this provider."
                      className="sm:col-span-2"
                    >
                      <div className="flex min-h-9 items-center gap-2 text-sm">
                        <label className="flex cursor-pointer items-center gap-2">
                          <SwitchControl
                            checked={form.autoRedirect}
                            label="Auto-redirect to provider"
                            onChange={(autoRedirect) => setForm((prev) => ({ ...prev, autoRedirect }))}
                          />
                          <span>{form.autoRedirect ? "Enabled" : "Disabled"}</span>
                        </label>
                      </div>
                    </Field>
                  </div>
                </details>
              </div>
            ) : (
              <div className="space-y-4">
                <Field label="IdP Entity ID">
                  <Input
                    value={form.idpEntityId}
                    placeholder="http://www.okta.com/exk1234567890"
                    onChange={(e) => setForm((prev) => ({ ...prev, idpEntityId: e.target.value }))}
                  />
                </Field>
                <Field label="IdP SSO URL">
                  <Input
                    value={form.idpSsoUrl}
                    placeholder="https://example.okta.com/app/guild/exk123/sso/saml"
                    onChange={(e) => setForm((prev) => ({ ...prev, idpSsoUrl: e.target.value }))}
                  />
                </Field>
                <Field label="IdP Certificate (PEM)" hint="Paste the IdP X.509 signing certificate in PEM format.">
                  <Textarea
                    rows={5}
                    className="font-mono text-sm"
                    value={form.idpCertificatePem}
                    placeholder={"-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----"}
                    onChange={(e) => setForm((prev) => ({ ...prev, idpCertificatePem: e.target.value }))}
                  />
                </Field>
                <Field
                  label="SP Entity ID (optional)"
                  hint={`Defaults to ${origin}/api/v1/auth/saml/metadata?provider=${form.slug || "<slug>"}`}
                >
                  <Input
                    value={form.spEntityId}
                    placeholder="Leave blank to use default SP metadata URL"
                    onChange={(e) => setForm((prev) => ({ ...prev, spEntityId: e.target.value }))}
                  />
                </Field>

                <details className="rounded-md border border-border bg-muted/20 px-3.5 py-2.5">
                  <summary className="flex cursor-pointer list-none items-center justify-between text-sm font-medium text-foreground">
                    <span>Attribute Mappings &amp; Advanced</span>
                    <Icon icon={ArrowDown01Icon} className="size-3.5 text-muted-foreground" />
                  </summary>
                  <div className="mt-3 grid gap-3 sm:grid-cols-2">
                    <Field label="Email attribute">
                      <Input
                        value={form.emailAttr}
                        placeholder="email"
                        onChange={(e) => setForm((prev) => ({ ...prev, emailAttr: e.target.value }))}
                      />
                    </Field>
                    <Field label="Display name attribute">
                      <Input
                        value={form.nameAttr}
                        placeholder="name"
                        onChange={(e) => setForm((prev) => ({ ...prev, nameAttr: e.target.value }))}
                      />
                    </Field>
                    <Field label="Given name attribute">
                      <Input
                        value={form.givenNameAttr}
                        placeholder="firstName"
                        onChange={(e) => setForm((prev) => ({ ...prev, givenNameAttr: e.target.value }))}
                      />
                    </Field>
                    <Field label="Family name attribute">
                      <Input
                        value={form.familyNameAttr}
                        placeholder="lastName"
                        onChange={(e) => setForm((prev) => ({ ...prev, familyNameAttr: e.target.value }))}
                      />
                    </Field>
                    <Field label="Picture attribute">
                      <Input
                        value={form.pictureAttr}
                        placeholder="picture"
                        onChange={(e) => setForm((prev) => ({ ...prev, pictureAttr: e.target.value }))}
                      />
                    </Field>
                    <Field label="Groups attribute">
                      <Input
                        value={form.groupsAttr}
                        placeholder="groups"
                        onChange={(e) => setForm((prev) => ({ ...prev, groupsAttr: e.target.value }))}
                      />
                    </Field>
                    <Field label="Roles attribute">
                      <Input
                        value={form.rolesAttr}
                        placeholder="roles"
                        onChange={(e) => setForm((prev) => ({ ...prev, rolesAttr: e.target.value }))}
                      />
                    </Field>
                    <Field label="Admin role">
                      <Input
                        value={form.samlAdminRole}
                        placeholder="guild-admin"
                        onChange={(e) => setForm((prev) => ({ ...prev, samlAdminRole: e.target.value }))}
                      />
                    </Field>
                    <Field label="Title attribute">
                      <Input
                        value={form.titleAttr}
                        placeholder="title"
                        onChange={(e) => setForm((prev) => ({ ...prev, titleAttr: e.target.value }))}
                      />
                    </Field>
                    <Field label="Department attribute">
                      <Input
                        value={form.departmentAttr}
                        placeholder="department"
                        onChange={(e) => setForm((prev) => ({ ...prev, departmentAttr: e.target.value }))}
                      />
                    </Field>
                    <Field
                      label="NameID format (optional)"
                      hint="Optional SAML NameIDFormat requested in AuthnRequest."
                      className="sm:col-span-2"
                    >
                      <Input
                        value={form.nameIdFormat}
                        placeholder="urn:oasis:names:tc:SAML:1.1:nameid-format:emailAddress"
                        onChange={(e) => setForm((prev) => ({ ...prev, nameIdFormat: e.target.value }))}
                      />
                    </Field>
                    <Field
                      label="Signed assertions"
                      hint="Require the IdP to cryptographically sign each SAML Assertion."
                      className="sm:col-span-2"
                    >
                      <div className="flex min-h-9 items-center gap-2 text-sm">
                        <label className="flex cursor-pointer items-center gap-2">
                          <SwitchControl
                            checked={form.wantAssertionsSigned}
                            label="Require signed SAML assertions"
                            onChange={(wantAssertionsSigned) => setForm((prev) => ({ ...prev, wantAssertionsSigned }))}
                          />
                          <span>{form.wantAssertionsSigned ? "Required" : "Not required"}</span>
                        </label>
                      </div>
                    </Field>
                  </div>
                </details>
              </div>
            )}

            {formError && (
              <p role="alert" className="text-sm text-destructive">
                {formError}
              </p>
            )}

            <DialogFooter>
              <Button type="button" variant="outline" onClick={() => setDialogOpen(false)}>
                Cancel
              </Button>
              <Button type="submit" disabled={savingProvider}>
                {savingProvider && <Spinner className="size-3.5" />}
                {editingProvider ? "Save changes" : "Create provider"}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>

      {/* Delete Provider Confirmation */}
      <AlertDialog open={deleteTarget !== null} onOpenChange={(open) => !open && setDeleteTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete “{deleteTarget?.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              Users will no longer be able to sign in through this identity provider. Existing user records are
              preserved.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              disabled={deletingProvider}
              onClick={() => void confirmDeleteProvider()}
            >
              {deletingProvider ? "Deleting…" : "Delete"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {/* Revoke SCIM Token Confirmation */}
      <AlertDialog open={revokeTarget !== null} onOpenChange={(open) => !open && setRevokeTarget(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Revoke SCIM token “{revokeTarget?.name}”?</AlertDialogTitle>
            <AlertDialogDescription>
              Any directory connector using this bearer token will immediately fail SCIM 2.0 authentication. This cannot
              be undone.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              className="bg-destructive text-white"
              disabled={revokingToken}
              onClick={() => void confirmRevokeToken()}
            >
              {revokingToken ? "Revoking…" : "Revoke"}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </div>
  );
}
