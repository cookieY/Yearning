import { useMemo, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router";
import { appToast as toast } from "@/shared/components/shadcn-dashboard/sonner/sonner-08";
import { Ban, CalendarClock, ChevronRight, Clock, Database, FilePlus2, Undo2 } from "lucide-react";
import type { Flow, QueryAccessRequest, QueryGrant } from "@/api/generated/client/yearningV4HTTPAPI.schemas";
import { SESSION_QUERY_KEY, useSession } from "@/features/auth/session-provider";
import {
  describeError,
  describeErrorText,
  isBusinessErrorCode,
} from "@/shared/api/error-display";
import { describeQueryErrorText } from "@/features/query/query-error-text";
import { matchGrantForQueryFlow, requestMatchesQueryFlow } from "@/features/query/query-sql-utils";
import { ErrorState } from "@/shared/components/status/status-components";
import { LoadingState } from "@/shared/components/status/loading-state";
import { EmptyState } from "@/shared/components/status/empty-state";
import { PageHeader, PageLayout } from "@/shared/components/page-layout";
import { PendingButton } from "@/shared/components/pending-button";
import { FieldError, RequiredLabel } from "@/shared/components/form-field";
import { Alert, AlertDescription, AlertTitle } from "@/shared/components/ui/alert";
import { Badge } from "@/shared/components/ui/badge";
import { Button } from "@/shared/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/shared/components/ui/card";
import { Checkbox } from "@/shared/components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/shared/components/ui/dialog";
import { Label } from "@/shared/components/ui/label";
import { QueryUntilReasonFields } from "@/features/query/query-workspace-dialogs";
import {
  useCreateAccessRequest,
  useCreateSession,
  useMyAccessRequests,
  useMyGrants,
  useMyQueryFlows,
  useMySessions,
  useRelinquishGrant,
} from "@/features/query/use-query-domain";
import {
  QueryReasonActionDialog,
  WithdrawQueryAccessDialog,
  type WithdrawQueryAccessTarget,
} from "@/features/query/withdraw-query-access-dialog";

/**
 * Query Entry (route /query; migration contract §2, UI spec §7.5).
 *
 * Flow cards are the primary entry. Whether entering requires approval comes
 * from `CurrentUser.query_approval_enabled` (defaulting to true when absent for
 * fail-closed compatibility), plus server-driven self-healing if the toggle
 * flips mid-session (4001 QUERY_GRANT_REQUIRED on session creation or 1010
 * INVALID_STATE_TRANSITION on access-request submission invalidates the cached
 * current-user session query).
 *
 * Flow matching: QueryAccessRequest exposes the frozen flow_id it was
 * submitted against, so active grants and pending requests bind strictly to
 * their own flow (PRD §5: grants and requests never cross query flows even
 * when two flows share overlapping datasource sets). Legacy payloads without
 * flow_id fall back to datasource-subset matching.
 */

import { formatTimestamp } from "@/shared/lib/timezones";

function formatExpiry(iso: string | null | undefined): string {
  return formatTimestamp(iso);
}

interface FlowGrantMatch {
  grant: QueryGrant;
  request: QueryAccessRequest;
  superseded: QueryGrant[];
}

function matchPendingRequestForFlow(flow: Flow, requests: QueryAccessRequest[]): QueryAccessRequest | null {
  const capabilityIds = new Set((flow.query_capabilities ?? []).map((capability) => capability.datasource_id));
  const candidates: QueryAccessRequest[] = [];
  for (const request of requests) {
    if (request.state !== "access_pending") continue;
    if (requestMatchesQueryFlow(flow, request, capabilityIds)) candidates.push(request);
  }
  if (candidates.length === 0) return null;
  return candidates.reduce((latest, current) =>
    current.created_at > latest.created_at ? current : latest,
  );
}

export default function QueryEntryPage() {
  const { t } = useTranslation();
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const session = useSession();
  const authenticated = session.status === "authenticated";
  const approvalEnabled = session.user?.query_approval_enabled ?? true;
  const flowsQuery = useMyQueryFlows(authenticated);
  const requestsQuery = useMyAccessRequests(authenticated, { scope: "requester" });
  const grantsQuery = useMyGrants(authenticated);
  const sessionsQuery = useMySessions(authenticated);
  const createSession = useCreateSession();

  const [requestFlow, setRequestFlow] = useState<Flow | null>(null);
  const [terminateTarget, setTerminateTarget] = useState<{
    flow: Flow;
    grant: QueryGrant;
    superseded: QueryGrant[];
  } | null>(null);
  const [withdrawTarget, setWithdrawTarget] = useState<WithdrawQueryAccessTarget | null>(null);
  const [entryError, setEntryError] = useState<string | null>(null);
  const [needsAccessHint, setNeedsAccessHint] = useState<string | null>(null);
  // §18.49 (owner ruling): the apply affordance only renders when approval is
  // enabled and the flow lacks an active grant (or when the server explicitly
  // answers QUERY_GRANT_REQUIRED if approval was re-enabled mid-session). With
  // query approval disabled (Q002 direct path) it never shows.
  const [needsAccessFlows, setNeedsAccessFlows] = useState<Set<string>>(new Set());
  const [enteringFlowId, setEnteringFlowId] = useState<string | null>(null);

  const flows = flowsQuery.data ?? [];
  const currentUserId = session.user?.id;
  const requests = useMemo(
    () =>
      currentUserId === undefined
        ? requestsQuery.data.items
        : requestsQuery.data.items.filter((request) => request.requester_user_id === currentUserId),
    [currentUserId, requestsQuery.data.items],
  );
  const grantById = useMemo(
    () => new Map((grantsQuery.data ?? []).map((grant) => [grant.id, grant])),
    [grantsQuery.data],
  );
  const sessions = (sessionsQuery.data.items).filter((row) => row.state === "active");
  const matches = useMemo(
    () => new Map(
      (flowsQuery.data ?? []).map((flow) => [
        flow.id,
        matchGrantForQueryFlow(flow, requests, grantsQuery.data ?? []),
      ]),
    ),
    [flowsQuery.data, grantsQuery.data, requests],
  );
  const pendingByFlow = useMemo(
    () => new Map(
      (flowsQuery.data ?? []).map((flow) => [
        flow.id,
        matchPendingRequestForFlow(flow, requests),
      ]),
    ),
    [flowsQuery.data, requests],
  );

  const enter = async (flow: Flow, match: FlowGrantMatch | null): Promise<void> => {
    setEntryError(null);
    setNeedsAccessHint(null);
    setEnteringFlowId(flow.id);
    try {
      // owner ruling 2026-10-31: the same datasource within the query validity window = the same session — leaving
      // and re-entering the page reuses the active session instead of opening a new one (so the "Active Sessions" list
      // no longer accumulates duplicates). Explicit "Exit Query" is the audited terminal action; a new session can only be
      // created after the current one ends. Matching rule: same eligibility (same grant for approval flows; null grant for direct entry)
      // + same datasource set.
      const wanted =
        match === null
          ? (flow.query_capabilities ?? []).map((capability) => capability.datasource_id)
          : [...match.request.datasource_ids];
      const signature = (ids: string[]) => [...ids].sort().join(",");
      const expectedGrant = match === null ? null : match.grant.id;
      const existing = sessions.find(
        (row) =>
          (expectedGrant === null ? row.grant_id == null : row.grant_id === expectedGrant) &&
          signature(row.capabilities.map((capability) => capability.datasource_id)) ===
            signature(wanted),
      );
      if (existing !== undefined) {
        void navigate(`/query/sessions/${existing.id}`);
        return;
      }
      const created = await createSession.mutateAsync({
        flow_id: flow.id,
        grant_id: match === null ? null : match.grant.id,
        datasource_ids:
          match === null
            ? (flow.query_capabilities ?? []).map((capability) => capability.datasource_id)
            : [...match.request.datasource_ids],
      });
      void navigate(`/query/sessions/${created.id}`);
    } catch (error) {
      if (isBusinessErrorCode(error, "QUERY_GRANT_REQUIRED")) {
        setNeedsAccessHint(flow.name);
        setNeedsAccessFlows((current) => new Set(current).add(flow.id));
        void queryClient.invalidateQueries({ queryKey: SESSION_QUERY_KEY });
        return;
      }
      setEntryError(describeErrorText(describeError(error, "createQuerySession")));
    } finally {
      setEnteringFlowId(null);
    }
  };

  const anyLoading = flowsQuery.isPending || requestsQuery.isPending || grantsQuery.isPending;
  const loadError = flowsQuery.error ?? requestsQuery.error ?? grantsQuery.error;

  return (
    <PageLayout data-testid="query-entry">
      <PageHeader
        icon={Database}
        title={t("query.entry.title")}
        description={t("query.entry.description")}
      />
      {entryError !== null && (
        <Alert variant="destructive" data-testid="query-entry-error">
          <AlertTitle>{t("query.entry.failed")}</AlertTitle>
          <AlertDescription>{entryError}</AlertDescription>
        </Alert>
      )}
      {approvalEnabled && needsAccessHint !== null && (
        <Alert data-testid="query-needs-access-hint">
          <AlertTitle>{t("query.entry.needsAccessTitle")}</AlertTitle>
          <AlertDescription>{t("query.entry.needsAccessDescription", { name: needsAccessHint })}</AlertDescription>
        </Alert>
      )}
      {approvalEnabled && requests.some((request) => request.state === "access_pending") && (
        <Alert data-testid="query-pending-hint">
          <AlertTitle>{t("query.entry.pendingTitle")}</AlertTitle>
          <AlertDescription>{t("query.entry.pendingDescription")}</AlertDescription>
        </Alert>
      )}

      {loadError !== null && (
        <ErrorState
          error={loadError}
          operationId="listCurrentUserFlows"
          onRetry={() => {
            void flowsQuery.refetch();
            void requestsQuery.refetch();
            void grantsQuery.refetch();
          }}
        />
      )}
      {loadError === null && anyLoading && <LoadingState variant="page" />}

      {loadError === null && !anyLoading && (
        <>
          {flows.length === 0 && sessions.length === 0 && (
            <div className="rounded-xl border">
              <EmptyState
                title={t("query.entry.emptyTitle")}
                description={t("query.entry.emptyDescription")}
                testId="query-entry-empty"
              />
            </div>
          )}

          {flows.length > 0 && (
            <Card>
              <CardHeader className="pb-3">
                <CardTitle>{t("query.entry.flowsCard")}</CardTitle>
                <CardDescription>{t("query.entry.flowsDescription")}</CardDescription>
              </CardHeader>
              <CardContent className="flex flex-col gap-2">
                {flows.map((flow) => {
                  const match = matches.get(flow.id) ?? null;
                  const effectiveMatch = approvalEnabled ? match : null;
                  const pending = pendingByFlow.get(flow.id) ?? null;
                  const requiresAccess =
                    approvalEnabled &&
                    (needsAccessFlows.has(flow.id) ||
                      (match === null &&
                        flow.flow_type === "query_access" &&
                        (flow.approval_steps?.length ?? 0) > 0));
                  return (
                    <div
                      key={flow.id}
                      className="flex flex-row items-center justify-between gap-3 rounded-lg border px-3 py-2"
                      data-testid={`query-flow-${flow.id}`}
                    >
                      <div className="flex min-w-0 flex-col gap-1">
                        <span className="truncate text-sm font-medium">{flow.name}</span>
                        <span className="text-muted-foreground flex flex-wrap items-center gap-1 text-xs">
                          <Database className="size-3" />
                          {(flow.query_capabilities ?? []).length}
                          {t("query.entry.datasourceCount")}
                          {(flow.query_capabilities ?? []).some((capability) => capability.can_export) && (
                            <Badge variant="secondary">{t("query.entry.exportable")}</Badge>
                          )}
                        </span>
                        {effectiveMatch !== null && (
                          <span className="flex items-center gap-1 text-xs" data-testid={`query-flow-expiry-${flow.id}`}>
                            <CalendarClock className="size-3" />
                            {t("query.entry.grantExpires", { time: formatExpiry(effectiveMatch.grant.expires_at) })}
                          </span>
                        )}
                      </div>
                      <div className="flex shrink-0 flex-row gap-2">
                        {/* owner ruling 2026-10-31 round 6 + Yearning issue 1276: hide "Enter Query" when approval is enabled and
                            the user has no grant eligibility. When query.approval_enabled is false, query_access flows still
                            carry 1..10 template approval_steps, so direct entry is offered without requiring a grant or
                            blocking behind stale pending requests; §18.49 server-driven handling remains as fallback
                            (approval re-enabled or grant expiring mid-flight -> 4001 -> needsAccessFlows). */}
                        {approvalEnabled && match === null && pending !== null ? (
                          <>
                            <Button
                              size="sm"
                              variant="outline"
                              disabled
                              data-testid={`query-flow-pending-${flow.id}`}
                            >
                              <Clock />
                              {t("query.request.state.access_pending")}
                            </Button>
                            <Button
                              size="sm"
                              variant="outline"
                              onClick={() => { setWithdrawTarget({ label: flow.name, request: pending }); }}
                              data-testid={`query-flow-withdraw-${flow.id}`}
                            >
                              <Undo2 aria-hidden />
                              {t("query.entry.withdraw")}
                            </Button>
                          </>
                        ) : requiresAccess ? (
                          <Button size="sm" variant="outline" onClick={() => { setRequestFlow(flow); }} data-testid={`query-flow-apply-${flow.id}`}>
                            <FilePlus2 />
                            {t("query.entry.applyAccess")}
                          </Button>
                        ) : (
                          <>
                            {effectiveMatch !== null && (
                              <Button
                                size="sm"
                                variant="destructive"
                                onClick={() => {
                                  setTerminateTarget({
                                    flow,
                                    grant: effectiveMatch.grant,
                                    superseded: effectiveMatch.superseded,
                                  });
                                }}
                                data-testid={`query-flow-terminate-${flow.id}`}
                              >
                                <Ban />
                                {t("query.entry.terminate")}
                              </Button>
                            )}
                            <PendingButton
                              size="sm"
                              pending={createSession.isPending && enteringFlowId === flow.id}
                              disabled={createSession.isPending && enteringFlowId !== flow.id}
                              onClick={() => { void enter(flow, effectiveMatch); }}
                              data-testid={`query-flow-enter-${flow.id}`}
                            >
                              {t("query.entry.enter")}
                              <ChevronRight />
                            </PendingButton>
                          </>
                        )}
                      </div>
                    </div>
                  );
                })}
              </CardContent>
            </Card>
          )}

          {sessions.length > 0 && (
            <Card>
              <CardHeader className="pb-3">
                <CardTitle>{t("query.entry.sessionsCard")}</CardTitle>
                <CardDescription>{t("query.entry.sessionsDescription")}</CardDescription>
              </CardHeader>
              <CardContent className="flex flex-col gap-2">
                {sessions.map((row) => {
                  const sessionGrant = row.grant_id == null ? undefined : grantById.get(row.grant_id);
                  return (
                    <button
                      key={row.id}
                      type="button"
                      onClick={() => { void navigate(`/query/sessions/${row.id}`); }}
                      className="flex flex-row items-center justify-between gap-3 rounded-lg border px-3 py-2 text-left hover:bg-accent"
                      data-testid={`query-session-${row.id}`}
                    >
                      <span className="text-muted-foreground truncate font-mono text-xs">{row.id}</span>
                      <span className="flex shrink-0 items-center gap-2">
                        <Badge variant="secondary">{t(`query.session.state.${row.state}`)}</Badge>
                        <span
                          className="text-muted-foreground text-xs"
                          data-testid={`query-session-expiry-${row.id}`}
                        >
                          {sessionGrant?.expires_at !== null && sessionGrant?.expires_at !== undefined
                            ? t("query.entry.sessionExpires", { time: formatExpiry(sessionGrant.expires_at) })
                            : row.grant_id === null || row.grant_id === undefined
                              ? t("query.entry.sessionNoExpiry")
                              : "—"}
                        </span>
                        <ChevronRight className="size-4" />
                      </span>
                    </button>
                  );
                })}
              </CardContent>
            </Card>
          )}
        </>
      )}

      <AccessRequestDialog flow={requestFlow} onClose={() => { setRequestFlow(null); }} />
      <TerminateGrantDialog target={terminateTarget} onClose={() => { setTerminateTarget(null); }} />
      <WithdrawQueryAccessDialog target={withdrawTarget} onClose={() => { setWithdrawTarget(null); }} />
    </PageLayout>
  );
}

function TerminateGrantDialog({
  target,
  onClose,
}: {
  target: { flow: Flow; grant: QueryGrant; superseded: QueryGrant[] } | null;
  onClose: () => void;
}) {
  const { t } = useTranslation();
  const relinquish = useRelinquishGrant();

  return (
    <QueryReasonActionDialog
      open={target !== null}
      onClose={onClose}
      title={t("query.entry.terminateTitle", { name: target?.flow.name ?? "" })}
      description={t("query.entry.terminateDescription")}
      reasonLabel={t("query.entry.terminateReason")}
      defaultReason={t("query.entry.terminateDefaultReason")}
      confirmLabel={t("query.entry.terminateConfirm")}
      failedTitle={t("query.entry.terminateFailed")}
      submittedToast={t("query.entry.terminateSubmitted")}
      operationId="relinquishQueryGrant"
      pending={relinquish.isPending}
      testIdPrefix="query-terminate"
      onConfirm={async (reason) => {
        if (target === null) return;
        await relinquish.mutateAsync({
          grantId: target.grant.id,
          version: target.grant.version,
          reason,
        });
        for (const sib of target.superseded) {
          await relinquish.mutateAsync({
            grantId: sib.id,
            version: sib.version,
            reason,
          });
        }
      }}
    />
  );
}

function AccessRequestDialog({ flow, onClose }: { flow: Flow | null; onClose: () => void }) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const createRequest = useCreateAccessRequest();
  const [reason, setReason] = useState("");
  const [until, setUntil] = useState("");
  const [untilTime, setUntilTime] = useState("23:59");
  const [selected, setSelected] = useState<string[]>([]);
  const [errorText, setErrorText] = useState<string | null>(null);
  const [attemptedSubmit, setAttemptedSubmit] = useState(false);

  const capabilities = flow?.query_capabilities ?? [];
  const valid = reason.trim() !== "" && until !== "" && selected.length > 0;
  const datasourceError =
    attemptedSubmit && selected.length === 0
      ? t("validation.selectRequired", { field: t("query.apply.datasources") })
      : null;
  const untilError =
    attemptedSubmit && until === ""
      ? t("validation.required", { field: t("query.apply.until") })
      : null;
  const reasonError =
    attemptedSubmit && reason.trim() === ""
      ? t("validation.required", { field: t("query.apply.reason") })
      : null;

  const toggle = (datasourceId: string) => {
    setSelected((current) =>
      current.includes(datasourceId)
        ? current.filter((id) => id !== datasourceId)
        : [...current, datasourceId],
    );
  };

  const close = () => {
    setReason("");
    setUntil("");
    setUntilTime("23:59");
    setSelected([]);
    setErrorText(null);
    setAttemptedSubmit(false);
    onClose();
  };

  const submit = async () => {
    setAttemptedSubmit(true);
    if (flow === null || !valid) return;
    setErrorText(null);
    try {
      await createRequest.mutateAsync({
        flow_id: flow.id,
        datasource_ids: selected,
        // OBS-009 ruling (RCP): send wall-clock time (Z marker) at minute granularity, re-anchored server-side
        // in general.system_timezone so semantics stay consistent across multi-timezone teams.
        requested_until: `${until}T${untilTime}:00Z`,
        reason,
      });
      toast.success(t("query.apply.submitted"));
      close();
    } catch (error) {
      if (isBusinessErrorCode(error, "INVALID_STATE_TRANSITION")) {
        void queryClient.invalidateQueries({ queryKey: SESSION_QUERY_KEY });
      }
      const msg = describeQueryErrorText(describeError(error, "createQueryAccessRequest"));
      setErrorText(msg);
      toast.error(msg);
    }
  };

  return (
    <Dialog open={flow !== null} onOpenChange={(open) => { if (!open) close(); }}>
      <DialogContent data-testid="query-access-request-dialog">
        <DialogHeader>
          <DialogTitle>{t("query.apply.title", { name: flow?.name ?? "" })}</DialogTitle>
          <DialogDescription>{t("query.apply.description")}</DialogDescription>
        </DialogHeader>
        <div className="flex flex-col gap-3">
          <div className="flex flex-col gap-2">
            <RequiredLabel required>{t("query.apply.datasources")}</RequiredLabel>
            <p className="text-muted-foreground text-xs">{t("query.apply.datasourcesHint")}</p>
            <div className="flex max-h-40 flex-col gap-2 overflow-y-auto">
              {capabilities.map((capability) => (
                <div
                  key={capability.datasource_id}
                  className="flex flex-row items-center gap-3 rounded-lg border px-3 py-2 text-sm"
                >
                  <Checkbox
                    id={`query-apply-ds-${capability.datasource_id}`}
                    checked={selected.includes(capability.datasource_id)}
                    onCheckedChange={() => { toggle(capability.datasource_id); }}
                    data-testid={`query-apply-ds-${capability.datasource_id}`}
                  />
                  <Label
                    htmlFor={`query-apply-ds-${capability.datasource_id}`}
                    className="min-w-0 flex-1 cursor-pointer justify-between gap-3 text-xs font-normal"
                  >
                    <span className="truncate font-mono">{capability.datasource_name}</span>
                    {capability.can_export && <Badge variant="secondary">{t("query.entry.exportable")}</Badge>}
                  </Label>
                </div>
              ))}
            </div>
            <FieldError message={datasourceError} testId="query-apply-datasources-error" />
          </div>
          <QueryUntilReasonFields
            idPrefix="query-apply"
            until={until}
            onUntilChange={setUntil}
            untilTime={untilTime}
            onUntilTimeChange={setUntilTime}
            untilError={untilError}
            reason={reason}
            onReasonChange={setReason}
            reasonError={reasonError}
          />
          {errorText !== null && (
            <Alert variant="destructive" data-testid="query-apply-error">
              <AlertTitle>{t("query.apply.failed")}</AlertTitle>
              <AlertDescription>{errorText}</AlertDescription>
            </Alert>
          )}
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={close}>
            {t("common.cancel")}
          </Button>
          <PendingButton
            onClick={() => { void submit(); }}
            pending={createRequest.isPending}
            data-testid="query-apply-submit"
          >
            {t("query.apply.submit")}
          </PendingButton>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
