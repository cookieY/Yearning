import type {
  AiProvider,
  AiProviderConfigurationAllowedHeadsItem,
  AiProviderWrite,
} from "@/api/generated/client/yearningV4HTTPAPI.schemas";
export type SystemPromptProfile = "default" | "san";
export type RuleShardingStrategy = "legacy_uuid" | "semantic";

export const AI_PROVIDER_TASK_HEADS: readonly AiProviderConfigurationAllowedHeadsItem[] = [
  "ai-review",
  "ai-assistant",
  "ai-diagnose",
  "prompttool_ai",
] as const;

export function normalizeAllowedHeads(
  heads: readonly AiProviderConfigurationAllowedHeadsItem[] | undefined,
): AiProviderConfigurationAllowedHeadsItem[] {
  if (!heads || heads.length === 0) return [];
  const picked = new Set<AiProviderConfigurationAllowedHeadsItem>(heads);
  return AI_PROVIDER_TASK_HEADS.filter((head) => picked.has(head));
}

export function allowedHeadsEqual(
  a: readonly AiProviderConfigurationAllowedHeadsItem[],
  b: readonly AiProviderConfigurationAllowedHeadsItem[],
): boolean {
  return a.length === b.length && a.every((head, idx) => head === b[idx]);
}

export function isAllAllowedHeads(
  heads: readonly AiProviderConfigurationAllowedHeadsItem[],
): boolean {
  return heads.length === AI_PROVIDER_TASK_HEADS.length;
}

export function formAllowedHeadsFromApi(
  heads: readonly AiProviderConfigurationAllowedHeadsItem[] | undefined,
): AiProviderConfigurationAllowedHeadsItem[] {
  const normalized = normalizeAllowedHeads(heads);
  return normalized.length === 0 ? [...AI_PROVIDER_TASK_HEADS] : normalized;
}

export interface ProviderFormState {
  name: string;
  providerKind: string;
  baseUrl: string;
  modelName: string;
  enabled: boolean;
  selectionPriority: string;
  apiKey: string;
  // S008 generation parameters: string state uses "default" | "san" for prompt/privacy mode (omitted when "default"),
  // "" = provider default for reasoningEffort/maxTokens/contextWindow/temperature, while temperature "0" is an
  // explicit zero (still sent as 0 after Number conversion, never collapsed into default).
  systemPromptProfile: SystemPromptProfile;
  reasoningEffort: "" | "low" | "medium" | "high";
  maxTokens: string;
  contextWindow: string;
  temperature: string;
  allowedHeads: AiProviderConfigurationAllowedHeadsItem[];
  enableRuleSharding: boolean;
  shardingStrategy: RuleShardingStrategy;
  skillShardSize: string;
  expShardSize: string;
  maxShardConcurrency: string;
  /** Initial parameter snapshot: per-field undo (Revert Changes) restores to this; separated from "Use Provider Default"
      (clearing the value) semantics (deliverable: separate reverting edits from using provider defaults). */
  initialParams: {
    systemPromptProfile: SystemPromptProfile;
    reasoningEffort: "" | "low" | "medium" | "high";
    maxTokens: string;
    contextWindow: string;
    temperature: string;
    allowedHeads: AiProviderConfigurationAllowedHeadsItem[];
    enableRuleSharding: boolean;
    shardingStrategy: RuleShardingStrategy;
    skillShardSize: string;
    expShardSize: string;
    maxShardConcurrency: string;
  };
}

export const DEFAULT_GENERATION_PARAMS = {
  maxTokens: "8192",
  contextWindow: "32768",
  temperature: "0",
} as const;

export const DEFAULT_RULE_SHARDING = {
  shardingStrategy: "legacy_uuid" as RuleShardingStrategy,
  skillShardSize: "25",
  expShardSize: "20",
  maxShardConcurrency: "4",
} as const;

export function emptyProviderForm(): ProviderFormState {
  return {
    name: "",
    providerKind: "openai_compatible",
    baseUrl: "",
    modelName: "",
    enabled: true,
    selectionPriority: "10",
    apiKey: "",
    systemPromptProfile: "default",
    reasoningEffort: "",
    maxTokens: DEFAULT_GENERATION_PARAMS.maxTokens,
    contextWindow: DEFAULT_GENERATION_PARAMS.contextWindow,
    temperature: DEFAULT_GENERATION_PARAMS.temperature,
    allowedHeads: [...AI_PROVIDER_TASK_HEADS],
    enableRuleSharding: false,
    shardingStrategy: DEFAULT_RULE_SHARDING.shardingStrategy,
    skillShardSize: DEFAULT_RULE_SHARDING.skillShardSize,
    expShardSize: DEFAULT_RULE_SHARDING.expShardSize,
    maxShardConcurrency: DEFAULT_RULE_SHARDING.maxShardConcurrency,
    initialParams: {
      systemPromptProfile: "default",
      reasoningEffort: "",
      maxTokens: DEFAULT_GENERATION_PARAMS.maxTokens,
      contextWindow: DEFAULT_GENERATION_PARAMS.contextWindow,
      temperature: DEFAULT_GENERATION_PARAMS.temperature,
      allowedHeads: [...AI_PROVIDER_TASK_HEADS],
      enableRuleSharding: false,
      shardingStrategy: DEFAULT_RULE_SHARDING.shardingStrategy,
      skillShardSize: DEFAULT_RULE_SHARDING.skillShardSize,
      expShardSize: DEFAULT_RULE_SHARDING.expShardSize,
      maxShardConcurrency: DEFAULT_RULE_SHARDING.maxShardConcurrency,
    },
  };
}

/**
 * S008 parameter write semantics (M2): if all user-governed fields keep their initial values -> omit the entire
 * configuration key (retaining stored config); if any field is modified (or on Create with non-empty defaults) ->
 * supply an explicit object for full replacement, where keys left empty clear that user override (i.e. "Use Provider
 * Default"). Standard mode ("default") omits system_prompt_profile; Local Native mode ("san") sends "san" and omits
 * reasoning_effort. A trimmed "0" for temperature is preserved as explicit 0.
 */
export function configurationWrite(form: ProviderFormState, isCreate: boolean): AiProviderWrite["configuration"] {
  const initial = form.initialParams;
  const effectiveReasoningEffort = form.systemPromptProfile === "san" ? "" : form.reasoningEffort;
  const allowedHeads = normalizeAllowedHeads(form.allowedHeads);
  const initialAllowedHeads = normalizeAllowedHeads(initial.allowedHeads);
  const isRestricted = allowedHeads.length > 0 && !isAllAllowedHeads(allowedHeads);
  const hasCreateValues =
    isCreate &&
    (form.systemPromptProfile === "san" ||
      effectiveReasoningEffort !== "" ||
      form.maxTokens !== "" ||
      form.contextWindow !== "" ||
      form.temperature !== "" ||
      isRestricted ||
      form.enableRuleSharding);
  const touched =
    hasCreateValues ||
    form.systemPromptProfile !== initial.systemPromptProfile ||
    effectiveReasoningEffort !== initial.reasoningEffort ||
    form.maxTokens !== initial.maxTokens ||
    form.contextWindow !== initial.contextWindow ||
    form.temperature !== initial.temperature ||
    !allowedHeadsEqual(allowedHeads, initialAllowedHeads) ||
    form.enableRuleSharding !== initial.enableRuleSharding ||
    (form.enableRuleSharding &&
      (form.shardingStrategy !== initial.shardingStrategy ||
        form.skillShardSize !== initial.skillShardSize ||
        form.expShardSize !== initial.expShardSize ||
        form.maxShardConcurrency !== initial.maxShardConcurrency));
  if (!touched) return undefined;
  const configuration: NonNullable<AiProviderWrite["configuration"]> = {};
  if (form.systemPromptProfile === "san") configuration.system_prompt_profile = "san";
  if (effectiveReasoningEffort !== "") configuration.reasoning_effort = effectiveReasoningEffort;
  if (form.maxTokens !== "") {
    const parsed = Number(form.maxTokens);
    if (Number.isFinite(parsed) && form.maxTokens.trim() !== "") configuration.max_tokens = parsed;
  }
  if (form.contextWindow !== "") {
    const parsed = Number(form.contextWindow);
    if (Number.isFinite(parsed) && form.contextWindow.trim() !== "") configuration.context_window = parsed;
  }
  if (form.temperature !== "") {
    const parsed = Number(form.temperature);
    if (Number.isFinite(parsed) && form.temperature.trim() !== "") configuration.temperature = parsed;
  }
  if (isRestricted) {
    configuration.allowed_heads = allowedHeads;
  }
  if (form.enableRuleSharding) {
    configuration.enable_rule_sharding = true;
    configuration.sharding_strategy = form.shardingStrategy;
    const skillSz = Number(form.skillShardSize);
    const expSz = Number(form.expShardSize);
    const maxConc = Number(form.maxShardConcurrency);
    if (Number.isFinite(skillSz) && form.skillShardSize.trim() !== "") configuration.skill_shard_size = skillSz;
    if (Number.isFinite(expSz) && form.expShardSize.trim() !== "") configuration.exp_shard_size = expSz;
    if (Number.isFinite(maxConc) && form.maxShardConcurrency.trim() !== "") configuration.max_shard_concurrency = maxConc;
  } else if (initial.enableRuleSharding) {
    configuration.enable_rule_sharding = false;
  }
  return configuration;
}

/**
 * S008 parameter field validation (PRD §6 "save errors target specific fields"; backend
 * ValidateProviderConfiguration returns a generic 1001 without field names, so field targeting mirrors the contract
 * client-side): empty = provider default (unvalidated); max_tokens must be an integer 256..200000;
 * context_window must be a positive integer 1..2147483647;
 * temperature must be a number 0..2 ("0" is an explicit zero and valid). Returns an i18n message key.
 */
export function paramFieldErrors(form: ProviderFormState): {
  maxTokens: string | null;
  contextWindow: string | null;
  temperature: string | null;
  allowedHeads: string | null;
  skillShardSize: string | null;
  expShardSize: string | null;
  maxShardConcurrency: string | null;
} {
  const parsedMax = form.maxTokens.trim() === "" ? null : Number(form.maxTokens);
  const parsedContext = form.contextWindow.trim() === "" ? null : Number(form.contextWindow);
  const parsedTemp = form.temperature.trim() === "" ? null : Number(form.temperature);
  const parsedSkillSz = form.skillShardSize.trim() === "" ? Number.NaN : Number(form.skillShardSize);
  const parsedExpSz = form.expShardSize.trim() === "" ? Number.NaN : Number(form.expShardSize);
  const parsedConc = form.maxShardConcurrency.trim() === "" ? Number.NaN : Number(form.maxShardConcurrency);
  return {
    maxTokens:
      parsedMax === null || (Number.isInteger(parsedMax) && parsedMax >= 256 && parsedMax <= 200000)
        ? null
        : "admin.providers.gen.maxTokensInvalid",
    contextWindow:
      parsedContext === null || (Number.isInteger(parsedContext) && parsedContext >= 1 && parsedContext <= 2147483647)
        ? null
        : "admin.providers.gen.contextWindowInvalid",
    temperature:
      parsedTemp === null || (Number.isFinite(parsedTemp) && parsedTemp >= 0 && parsedTemp <= 2)
        ? null
        : "admin.providers.gen.temperatureInvalid",
    allowedHeads:
      form.allowedHeads.length === 0 ? "admin.providers.gen.allowedHeadsRequired" : null,
    skillShardSize:
      !form.enableRuleSharding || (Number.isInteger(parsedSkillSz) && parsedSkillSz >= 20 && parsedSkillSz <= 40)
        ? null
        : "admin.providers.gen.skillShardSizeInvalid",
    expShardSize:
      !form.enableRuleSharding || (Number.isInteger(parsedExpSz) && parsedExpSz >= 10 && parsedExpSz <= 30)
        ? null
        : "admin.providers.gen.expShardSizeInvalid",
    maxShardConcurrency:
      !form.enableRuleSharding || (Number.isInteger(parsedConc) && parsedConc >= 1 && parsedConc <= 4)
        ? null
        : "admin.providers.gen.maxShardConcurrencyInvalid",
  };
}

export function providerFormForEdit(provider: AiProvider): ProviderFormState {
  const initialPromptProfile: SystemPromptProfile =
    provider.configuration?.system_prompt_profile === "san" ? "san" : "default";
  const initialAllowedHeads = formAllowedHeadsFromApi(provider.configuration?.allowed_heads);
  const initialMaxTokens =
    provider.configuration?.max_tokens != null
      ? String(provider.configuration.max_tokens)
      : DEFAULT_GENERATION_PARAMS.maxTokens;
  const initialContextWindow =
    provider.configuration?.context_window != null
      ? String(provider.configuration.context_window)
      : DEFAULT_GENERATION_PARAMS.contextWindow;
  const initialTemperature =
    provider.configuration?.temperature != null
      ? String(provider.configuration.temperature)
      : DEFAULT_GENERATION_PARAMS.temperature;
  const initialEnableSharding = provider.configuration?.enable_rule_sharding === true;
  const initialShardingStrategy: RuleShardingStrategy =
    provider.configuration?.sharding_strategy === "semantic" ? "semantic" : "legacy_uuid";
  const initialSkillShardSize =
    provider.configuration?.skill_shard_size != null
      ? String(provider.configuration.skill_shard_size)
      : DEFAULT_RULE_SHARDING.skillShardSize;
  const initialExpShardSize =
    provider.configuration?.exp_shard_size != null
      ? String(provider.configuration.exp_shard_size)
      : DEFAULT_RULE_SHARDING.expShardSize;
  const initialMaxShardConcurrency =
    provider.configuration?.max_shard_concurrency != null
      ? String(provider.configuration.max_shard_concurrency)
      : DEFAULT_RULE_SHARDING.maxShardConcurrency;
  return {
    name: provider.name,
    providerKind: provider.provider_kind,
    baseUrl: provider.base_url,
    modelName: provider.model_name,
    enabled: provider.enabled,
    selectionPriority: String(provider.selection_priority),
    // Never prefilled: an empty key field on edit means "keep the stored
    // key" (gate: Secrets are never prefilled).
    apiKey: "",
    // S008 full parameter backfill: stored values take precedence, unconfigured fields prefill unified defaults (8192 / 32768 / 0).
    systemPromptProfile: initialPromptProfile,
    reasoningEffort: provider.configuration?.reasoning_effort ?? "",
    maxTokens: initialMaxTokens,
    contextWindow: initialContextWindow,
    temperature: initialTemperature,
    allowedHeads: initialAllowedHeads,
    enableRuleSharding: initialEnableSharding,
    shardingStrategy: initialShardingStrategy,
    skillShardSize: initialSkillShardSize,
    expShardSize: initialExpShardSize,
    maxShardConcurrency: initialMaxShardConcurrency,
    initialParams: {
      systemPromptProfile: initialPromptProfile,
      reasoningEffort: provider.configuration?.reasoning_effort ?? "",
      maxTokens: initialMaxTokens,
      contextWindow: initialContextWindow,
      temperature: initialTemperature,
      allowedHeads: [...initialAllowedHeads],
      enableRuleSharding: initialEnableSharding,
      shardingStrategy: initialShardingStrategy,
      skillShardSize: initialSkillShardSize,
      expShardSize: initialExpShardSize,
      maxShardConcurrency: initialMaxShardConcurrency,
    },
  };
}
