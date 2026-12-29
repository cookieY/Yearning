import type { Dispatch, SetStateAction } from "react";
import { useTranslation } from "react-i18next";
import { ExternalLink, Undo2 } from "lucide-react";
import {
  AI_PROVIDER_TASK_HEADS,
  allowedHeadsEqual,
  isAllAllowedHeads,
  normalizeAllowedHeads,
  paramFieldErrors,
  type ProviderFormState,
} from "@/routes/admin/admin-ai-provider-form-model";
import { Button } from "@/shared/components/ui/button";
import { Checkbox } from "@/shared/components/ui/checkbox";
import { RequiredLabel } from "@/shared/components/form-field";
import { Label } from "@/shared/components/ui/label";
import { NumberInput } from "@/shared/components/ui/number-input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/shared/components/ui/select";
import { cn } from "@/shared/lib/utils";

export interface ProviderParamErrorState {
  systemPromptProfile: string | null;
  maxTokens: string | null;
  contextWindow: string | null;
  temperature: string | null;
  allowedHeads: string | null;
  enableRuleSharding: string | null;
  shardingStrategy: string | null;
  skillShardSize: string | null;
  expShardSize: string | null;
  maxShardConcurrency: string | null;
}

export function ProviderGenerationTabContent({
  form,
  setForm,
  paramErrors,
  setParamErrors,
}: {
  form: ProviderFormState;
  setForm: Dispatch<SetStateAction<ProviderFormState>>;
  paramErrors: ProviderParamErrorState;
  setParamErrors: Dispatch<SetStateAction<ProviderParamErrorState>>;
}) {
  const { t } = useTranslation();

  const validateFieldOnBlur = (field: keyof ReturnType<typeof paramFieldErrors>) => {
    const key = paramFieldErrors(form)[field];
    setParamErrors((current) => ({ ...current, [field]: key !== null ? t(key) : null }));
  };

  const resolvedProfileMessage =
    form.systemPromptProfile === "san"
      ? t("admin.providers.gen.promptProfileStatusSan")
      : t("admin.providers.gen.promptProfileStatusDefault");

  return (
    <div className="flex flex-col gap-4" data-testid="provider-generation-panel">
      <p className="text-muted-foreground text-xs">{t("admin.providers.gen.hint")}</p>
      <div className="flex flex-col gap-1">
        <Label htmlFor="provider-gen-prompt-profile">{t("admin.providers.gen.promptProfile")}</Label>
        <div className="flex items-center gap-2">
          <Select
            value={form.systemPromptProfile}
            onValueChange={(next) => {
              if (next === null) return;
              setParamErrors((current) => ({ ...current, systemPromptProfile: null }));
              setForm((prev) => ({ ...prev, systemPromptProfile: next }));
            }}
          >
            <SelectTrigger
              id="provider-gen-prompt-profile"
              data-testid="provider-gen-prompt-profile"
              aria-invalid={paramErrors.systemPromptProfile !== null}
              className="min-w-0 flex-1"
            >
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="default">{t("admin.providers.gen.promptProfileDefault")}</SelectItem>
              <SelectItem value="san">{t("admin.providers.gen.promptProfileSan")}</SelectItem>
            </SelectContent>
          </Select>
          <ParamRevertButton
            dirty={form.systemPromptProfile !== form.initialParams.systemPromptProfile}
            testId="provider-gen-prompt-profile-revert"
            onRevert={() => {
              setParamErrors((current) => ({ ...current, systemPromptProfile: null }));
              setForm((prev) => ({
                ...prev,
                systemPromptProfile: prev.initialParams.systemPromptProfile,
              }));
            }}
          />
        </div>
        <p className="text-muted-foreground text-xs" data-testid="provider-gen-prompt-profile-status">
          {resolvedProfileMessage}
        </p>
        {form.systemPromptProfile === "san" ? (
          <a
            href="https://huggingface.co/yearningLab/Vigil-4B#quick-start"
            target="_blank"
            rel="noopener noreferrer"
            data-testid="provider-gen-vigil-4b-link"
            className="inline-flex w-fit items-center gap-1 text-xs font-medium text-primary underline-offset-4 hover:underline"
          >
            {t("admin.providers.gen.promptProfileSanDocsLink")}
            <ExternalLink className="size-3" aria-hidden />
          </a>
        ) : null}
        {paramErrors.systemPromptProfile !== null && (
          <p className="text-destructive text-xs" data-testid="provider-gen-prompt-profile-error">
            {paramErrors.systemPromptProfile}
          </p>
        )}
      </div>
      {form.systemPromptProfile !== "san" && (
        <div className="flex flex-col gap-1">
          <Label htmlFor="provider-gen-reasoning">{t("admin.providers.gen.reasoningEffort")}</Label>
          <div className="flex items-center gap-2">
            <Select
              value={form.reasoningEffort === "" ? "default" : form.reasoningEffort}
              onValueChange={(next) => {
                if (next === null) return;
                const value = next === "default" ? "" : (next as "low" | "medium" | "high");
                setForm({ ...form, reasoningEffort: value });
              }}
            >
              <SelectTrigger id="provider-gen-reasoning" data-testid="provider-gen-reasoning" className="w-48">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="default">{t("admin.providers.gen.reasoningEffortDefault")}</SelectItem>
                <SelectItem value="low">low</SelectItem>
                <SelectItem value="medium">medium</SelectItem>
                <SelectItem value="high">high</SelectItem>
              </SelectContent>
            </Select>
            <ParamRevertButton
              dirty={form.reasoningEffort !== form.initialParams.reasoningEffort}
              onRevert={() => {
                setForm((prev) => ({ ...prev, reasoningEffort: prev.initialParams.reasoningEffort }));
              }}
            />
          </div>
        </div>
      )}
      <div className="flex flex-col gap-1">
        <Label htmlFor="provider-gen-max-tokens">{t("admin.providers.gen.maxTokens")}</Label>
        <div className="flex items-center gap-2">
          <NumberInput
            id="provider-gen-max-tokens"
            min={256}
            max={200000}
            value={form.maxTokens}
            onChange={(event) => {
              setParamErrors((current) => ({ ...current, maxTokens: null }));
              setForm({ ...form, maxTokens: event.target.value });
            }}
            onBlur={() => {
              validateFieldOnBlur("maxTokens");
            }}
            placeholder={t("admin.providers.gen.reasoningEffortDefault")}
            aria-invalid={paramErrors.maxTokens !== null}
            data-testid="provider-gen-max-tokens"
            className="font-mono"
            wrapperClassName="w-60 shrink-0"
          />
          <span className="text-muted-foreground text-xs">{t("admin.providers.gen.maxTokensRange")}</span>
          <ParamRevertButton
            dirty={form.maxTokens !== form.initialParams.maxTokens}
            onRevert={() => {
              setForm((prev) => ({ ...prev, maxTokens: prev.initialParams.maxTokens }));
            }}
          />
        </div>
        {paramErrors.maxTokens !== null && (
          <p className="text-destructive text-xs" data-testid="provider-gen-max-tokens-error">
            {paramErrors.maxTokens}
          </p>
        )}
      </div>
      <div className="flex flex-col gap-1">
        <Label htmlFor="provider-gen-context-window">{t("admin.providers.gen.contextWindow")}</Label>
        <div className="flex items-center gap-2">
          <NumberInput
            id="provider-gen-context-window"
            min={1}
            max={2147483647}
            value={form.contextWindow}
            onChange={(event) => {
              setParamErrors((current) => ({ ...current, contextWindow: null }));
              setForm({ ...form, contextWindow: event.target.value });
            }}
            onBlur={() => {
              validateFieldOnBlur("contextWindow");
            }}
            placeholder={t("admin.providers.gen.contextWindowUnspecified")}
            aria-invalid={paramErrors.contextWindow !== null}
            data-testid="provider-gen-context-window"
            className="font-mono"
            wrapperClassName="w-60 shrink-0"
          />
          <span className="text-muted-foreground text-xs">{t("admin.providers.gen.contextWindowHint")}</span>
          <ParamRevertButton
            dirty={form.contextWindow !== form.initialParams.contextWindow}
            onRevert={() => {
              setForm((prev) => ({ ...prev, contextWindow: prev.initialParams.contextWindow }));
            }}
            testId="provider-gen-context-window-revert"
          />
        </div>
        {paramErrors.contextWindow !== null && (
          <p className="text-destructive text-xs" data-testid="provider-gen-context-window-error">
            {paramErrors.contextWindow}
          </p>
        )}
      </div>
      <div className="flex flex-col gap-1">
        <Label htmlFor="provider-gen-temperature">{t("admin.providers.gen.temperature")}</Label>
        <div className="flex items-center gap-2">
          <NumberInput
            id="provider-gen-temperature"
            min={0}
            max={2}
            step={0.1}
            value={form.temperature}
            onChange={(event) => {
              setParamErrors((current) => ({ ...current, temperature: null }));
              setForm({ ...form, temperature: event.target.value });
            }}
            onBlur={() => {
              validateFieldOnBlur("temperature");
            }}
            placeholder={t("admin.providers.gen.reasoningEffortDefault")}
            aria-invalid={paramErrors.temperature !== null}
            data-testid="provider-gen-temperature"
            className="font-mono"
            wrapperClassName="w-60 shrink-0"
          />
          <span className="text-muted-foreground text-xs">{t("admin.providers.gen.temperatureRange")}</span>
          <ParamRevertButton
            dirty={form.temperature !== form.initialParams.temperature}
            onRevert={() => {
              setForm((prev) => ({ ...prev, temperature: prev.initialParams.temperature }));
            }}
          />
        </div>
        {paramErrors.temperature !== null && (
          <p className="text-destructive text-xs" data-testid="provider-gen-temperature-error">
            {paramErrors.temperature}
          </p>
        )}
      </div>
      <div className="flex flex-col gap-1.5">
        <div className="flex items-center justify-between gap-2">
          <RequiredLabel>{t("admin.providers.gen.allowedHeads")}</RequiredLabel>
          <div className="flex items-center gap-1">
            {!isAllAllowedHeads(form.allowedHeads) && (
              <Button
                type="button"
                size="sm"
                variant="ghost"
                onClick={() => {
                  setParamErrors((current) => ({ ...current, allowedHeads: null }));
                  setForm((prev) => ({ ...prev, allowedHeads: [...AI_PROVIDER_TASK_HEADS] }));
                }}
                data-testid="provider-gen-allowed-heads-clear"
              >
                {t("admin.providers.gen.allowedHeadsClear")}
              </Button>
            )}
            <ParamRevertButton
              dirty={!allowedHeadsEqual(form.allowedHeads, form.initialParams.allowedHeads)}
              testId="provider-gen-allowed-heads-revert"
              onRevert={() => {
                setParamErrors((current) => ({ ...current, allowedHeads: null }));
                setForm((prev) => ({ ...prev, allowedHeads: [...prev.initialParams.allowedHeads] }));
              }}
            />
          </div>
        </div>
        <div
          role="group"
          aria-label={t("admin.providers.gen.allowedHeads")}
          aria-invalid={paramErrors.allowedHeads !== null}
          data-testid="provider-gen-allowed-heads"
          className={cn(
            "grid grid-cols-1 gap-2 rounded-md border p-2.5 sm:grid-cols-2",
            paramErrors.allowedHeads !== null ? "border-destructive" : "border-border",
          )}
        >
          {AI_PROVIDER_TASK_HEADS.map((head) => {
            const id = `provider-gen-allowed-head-${head}`;
            return (
              <div key={head} className="flex items-start gap-2">
                <Checkbox
                  id={id}
                  checked={form.allowedHeads.includes(head)}
                  onCheckedChange={(checked) => {
                    setParamErrors((current) => ({ ...current, allowedHeads: null }));
                    setForm((prev) => ({
                      ...prev,
                      allowedHeads: checked
                        ? normalizeAllowedHeads([...prev.allowedHeads, head])
                        : prev.allowedHeads.filter((h) => h !== head),
                    }));
                  }}
                  data-testid={id}
                />
                <Label htmlFor={id} className="flex min-w-0 cursor-pointer flex-col gap-0.5 font-normal">
                  <span className="text-xs font-medium text-foreground">
                    {t(`admin.providers.gen.allowedHeadLabels.${head}`)}
                  </span>
                  <span className="font-mono text-[11px] text-muted-foreground">{head}</span>
                </Label>
              </div>
            );
          })}
        </div>
        <p className="text-muted-foreground text-xs" data-testid="provider-gen-allowed-heads-status">
          {isAllAllowedHeads(form.allowedHeads)
            ? t("admin.providers.gen.allowedHeadsStatusAll")
            : t("admin.providers.gen.allowedHeadsStatusRestricted", { count: form.allowedHeads.length })}
        </p>
        <p className="text-muted-foreground text-xs">{t("admin.providers.gen.allowedHeadsHint")}</p>
        {paramErrors.allowedHeads !== null && (
          <p className="text-destructive text-xs" data-testid="provider-gen-allowed-heads-error">
            {paramErrors.allowedHeads}
          </p>
        )}
      </div>
      <div className="flex flex-col gap-2 rounded-md border border-border p-3" data-testid="provider-gen-rule-sharding-section">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2">
            <Checkbox
              id="provider-gen-enable-rule-sharding"
              checked={form.enableRuleSharding}
              onCheckedChange={(checked) => {
                setParamErrors((current) => ({
                  ...current,
                  enableRuleSharding: null,
                  shardingStrategy: null,
                  skillShardSize: null,
                  expShardSize: null,
                  maxShardConcurrency: null,
                }));
                setForm((prev) => ({ ...prev, enableRuleSharding: checked }));
              }}
              data-testid="provider-gen-enable-rule-sharding"
            />
            <Label htmlFor="provider-gen-enable-rule-sharding" className="cursor-pointer font-medium">
              {t("admin.providers.gen.enableRuleSharding")}
            </Label>
          </div>
          <ParamRevertButton
            dirty={form.enableRuleSharding !== form.initialParams.enableRuleSharding}
            testId="provider-gen-enable-rule-sharding-revert"
            onRevert={() => {
              setParamErrors((current) => ({ ...current, enableRuleSharding: null }));
              setForm((prev) => ({ ...prev, enableRuleSharding: prev.initialParams.enableRuleSharding }));
            }}
          />
        </div>
        <p className="text-muted-foreground text-xs">{t("admin.providers.gen.ruleShardingHint")}</p>
        {paramErrors.enableRuleSharding !== null && (
          <p className="text-destructive text-xs" data-testid="provider-gen-enable-rule-sharding-error">
            {paramErrors.enableRuleSharding}
          </p>
        )}
        {form.enableRuleSharding && (
          <div className="mt-1 flex flex-col gap-3">
            <div className="flex flex-col gap-1">
              <div className="flex items-center justify-between gap-1">
                <Label htmlFor="provider-gen-sharding-strategy" className="text-xs">
                  {t("admin.providers.gen.shardingStrategy")}
                </Label>
                <ParamRevertButton
                  dirty={form.shardingStrategy !== form.initialParams.shardingStrategy}
                  testId="provider-gen-sharding-strategy-revert"
                  onRevert={() => {
                    setParamErrors((current) => ({ ...current, shardingStrategy: null }));
                    setForm((prev) => ({ ...prev, shardingStrategy: prev.initialParams.shardingStrategy }));
                  }}
                />
              </div>
              <Select
                value={form.shardingStrategy}
                onValueChange={(next) => {
                  if (next === null) return;
                  setParamErrors((current) => ({ ...current, shardingStrategy: null }));
                  setForm((prev) => ({ ...prev, shardingStrategy: next }));
                }}
              >
                <SelectTrigger
                  id="provider-gen-sharding-strategy"
                  data-testid="provider-gen-sharding-strategy"
                  aria-invalid={paramErrors.shardingStrategy !== null}
                  className="w-full"
                >
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="legacy_uuid">{t("admin.providers.gen.shardingStrategyLegacyUuid")}</SelectItem>
                  <SelectItem value="semantic">{t("admin.providers.gen.shardingStrategySemantic")}</SelectItem>
                </SelectContent>
              </Select>
              <span className="text-muted-foreground text-[11px]">{t("admin.providers.gen.shardingStrategyHint")}</span>
              {paramErrors.shardingStrategy !== null && (
                <p className="text-destructive text-xs" data-testid="provider-gen-sharding-strategy-error">
                  {paramErrors.shardingStrategy}
                </p>
              )}
            </div>
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div className="flex flex-col gap-1">
              <div className="flex items-center justify-between gap-1">
                <Label htmlFor="provider-gen-skill-shard-size" className="text-xs">
                  {t("admin.providers.gen.skillShardSize")}
                </Label>
                <ParamRevertButton
                  dirty={form.skillShardSize !== form.initialParams.skillShardSize}
                  testId="provider-gen-skill-shard-size-revert"
                  onRevert={() => {
                    setParamErrors((current) => ({ ...current, skillShardSize: null }));
                    setForm((prev) => ({ ...prev, skillShardSize: prev.initialParams.skillShardSize }));
                  }}
                />
              </div>
              <NumberInput
                id="provider-gen-skill-shard-size"
                min={20}
                max={40}
                value={form.skillShardSize}
                onChange={(event) => {
                  setParamErrors((current) => ({ ...current, skillShardSize: null }));
                  setForm((prev) => ({ ...prev, skillShardSize: event.target.value }));
                }}
                onBlur={() => {
                  validateFieldOnBlur("skillShardSize");
                }}
                aria-invalid={paramErrors.skillShardSize !== null}
                data-testid="provider-gen-skill-shard-size"
                className="font-mono"
              />
              <span className="text-muted-foreground text-[11px]">{t("admin.providers.gen.skillShardSizeRange")}</span>
              {paramErrors.skillShardSize !== null && (
                <p className="text-destructive text-xs" data-testid="provider-gen-skill-shard-size-error">
                  {paramErrors.skillShardSize}
                </p>
              )}
            </div>
            <div className="flex flex-col gap-1">
              <div className="flex items-center justify-between gap-1">
                <Label htmlFor="provider-gen-exp-shard-size" className="text-xs">
                  {t("admin.providers.gen.expShardSize")}
                </Label>
                <ParamRevertButton
                  dirty={form.expShardSize !== form.initialParams.expShardSize}
                  testId="provider-gen-exp-shard-size-revert"
                  onRevert={() => {
                    setParamErrors((current) => ({ ...current, expShardSize: null }));
                    setForm((prev) => ({ ...prev, expShardSize: prev.initialParams.expShardSize }));
                  }}
                />
              </div>
              <NumberInput
                id="provider-gen-exp-shard-size"
                min={10}
                max={30}
                value={form.expShardSize}
                onChange={(event) => {
                  setParamErrors((current) => ({ ...current, expShardSize: null }));
                  setForm((prev) => ({ ...prev, expShardSize: event.target.value }));
                }}
                onBlur={() => {
                  validateFieldOnBlur("expShardSize");
                }}
                aria-invalid={paramErrors.expShardSize !== null}
                data-testid="provider-gen-exp-shard-size"
                className="font-mono"
              />
              <span className="text-muted-foreground text-[11px]">{t("admin.providers.gen.expShardSizeRange")}</span>
              {paramErrors.expShardSize !== null && (
                <p className="text-destructive text-xs" data-testid="provider-gen-exp-shard-size-error">
                  {paramErrors.expShardSize}
                </p>
              )}
            </div>
            <div className="flex flex-col gap-1">
              <div className="flex items-center justify-between gap-1">
                <Label htmlFor="provider-gen-max-shard-concurrency" className="text-xs">
                  {t("admin.providers.gen.maxShardConcurrency")}
                </Label>
                <ParamRevertButton
                  dirty={form.maxShardConcurrency !== form.initialParams.maxShardConcurrency}
                  testId="provider-gen-max-shard-concurrency-revert"
                  onRevert={() => {
                    setParamErrors((current) => ({ ...current, maxShardConcurrency: null }));
                    setForm((prev) => ({ ...prev, maxShardConcurrency: prev.initialParams.maxShardConcurrency }));
                  }}
                />
              </div>
              <NumberInput
                id="provider-gen-max-shard-concurrency"
                min={1}
                max={4}
                value={form.maxShardConcurrency}
                onChange={(event) => {
                  setParamErrors((current) => ({ ...current, maxShardConcurrency: null }));
                  setForm((prev) => ({ ...prev, maxShardConcurrency: event.target.value }));
                }}
                onBlur={() => {
                  validateFieldOnBlur("maxShardConcurrency");
                }}
                aria-invalid={paramErrors.maxShardConcurrency !== null}
                data-testid="provider-gen-max-shard-concurrency"
                className="font-mono"
              />
              <span className="text-muted-foreground text-[11px]">{t("admin.providers.gen.maxShardConcurrencyRange")}</span>
              {paramErrors.maxShardConcurrency !== null && (
                <p className="text-destructive text-xs" data-testid="provider-gen-max-shard-concurrency-error">
                  {paramErrors.maxShardConcurrency}
                </p>
              )}
            </div>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

/** Per-field undo (restores initial snapshot); separated from "Use Provider Default" (clearing the value). */
function ParamRevertButton({
  dirty,
  onRevert,
  testId = "provider-gen-revert",
}: {
  dirty: boolean;
  onRevert: () => void;
  testId?: string;
}) {
  const { t } = useTranslation();
  if (!dirty) return null;
  return (
    <Button
      type="button"
      size="sm"
      variant="ghost"
      onClick={onRevert}
      data-testid={testId}
      aria-label={t("admin.providers.gen.revert")}
      title={t("admin.providers.gen.revert")}
    >
      <Undo2 aria-hidden />
    </Button>
  );
}
