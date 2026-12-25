// rule_sharding_semantic.go implements deterministic semantic rule bucketing,
// First-Fit Decreasing bin packing, and bounded exemption/override broadcasting
// for the "semantic" exclusive rule sharding strategy.
package application

import (
	"regexp"
	"sort"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
)

const maxBroadcastExemptions = 5

type semanticRuleBucket string

const (
	semanticBucketExemptionOverride semanticRuleBucket = "exemption_override"
	semanticBucketIndexConstraint   semanticRuleBucket = "index_constraint"
	semanticBucketDDLTableColumn    semanticRuleBucket = "ddl_table_column"
	semanticBucketDMLWriteSafety    semanticRuleBucket = "dml_write_safety"
	semanticBucketQueryPerfScan     semanticRuleBucket = "query_perf_scan"
	semanticBucketPrivilegeSecurity semanticRuleBucket = "privilege_security"
	semanticBucketNamingStyle       semanticRuleBucket = "naming_style"
	semanticBucketOther             semanticRuleBucket = "other"
)

var semanticBucketOrder = map[semanticRuleBucket]int{
	semanticBucketExemptionOverride: 0,
	semanticBucketIndexConstraint:   1,
	semanticBucketDDLTableColumn:    2,
	semanticBucketDMLWriteSafety:    3,
	semanticBucketQueryPerfScan:     4,
	semanticBucketPrivilegeSecurity: 5,
	semanticBucketNamingStyle:       6,
	semanticBucketOther:             7,
}

var (
	// Strip negation/prohibition phrases before exemption matching so mandatory
	// rules ("no exceptions", "forbid bypass") are never broadcast as overrides.
	reExemptionNegationEN = regexp.MustCompile(
		`(?i)\b(?:no\s+exceptions?|without\s+exceptions?|not\s+exempt(?:ed)?|(?:forbid|prohibit|disallow|ban|deny|prevent)(?:s|ed|ing)?\s+(?:any\s+|all\s+)?(?:bypass(?:ing)?|override(?:s|ing)?|exception(?:s)?|waiver(?:s)?)|do\s+not\s+(?:bypass|override|exempt)|never\s+(?:bypass|override|exempt)|pl/pgsql\s+exception|exception\s+block)\b`,
	)

	// Strip benign restriction / inline-note phrases before exemption detection.
	exemptionBenignPhrases = []string{
		"charset-allowlist",
		"collation-allowlist",
		"ddl-allow-create-view",
		"ddl-allow-partition",
		"\u5141\u8bb8\u5217\u8868",             // allow list
		"\u4ec5\u5141\u8bb8",                   // only allow
		"\u9ed8\u8ba4\u8c41\u514d",             // default exempt (e.g. PK implicitly NOT NULL)
		"\u4ec5\u544a\u8b66\u4e0d\u963b\u65ad", // warn-only non-blocking
	}

	reExemptionOverrideEN = regexp.MustCompile(
		`(?i)\b(?:exempt(?:ion|ed|s)?\s+(?:clause|rule|policy|condition)|(?:allow|permit|grant)(?:s|ed|ing)?\s+(?:an?\s+)?(?:exemption|exception|override|bypass|waiver)|(?:exception|override|waiver)\s+(?:clause|rule|policy)|bypass\s+(?:check|rule|block|gate)|whitelist\s+(?:exempt(?:ion)?|bypass|pass|override)|(?:ops|operational)\s+context|maintenance\s+window)\b`,
	)

	exemptionOverrideZH = []string{
		"\u8fd0\u7ef4\u4e0a\u4e0b\u6587", // operational context
		"\u7ef4\u62a4\u7a97\u53e3",       // maintenance window
		"\u53d8\u66f4\u7a97\u53e3",       // change window
		"\u7279\u6279\u653e\u884c",       // special approval pass
		"\u8c41\u514d\u6761\u6b3e",       // exemption clause
		"\u8c41\u514d\u89c4\u5219",       // exemption rule
		"\u53ef\u8c41\u514d",             // exemptible
		"\u4e88\u4ee5\u8c41\u514d",       // grant exemption
		"\u4f8b\u5916\u6761\u6b3e",       // exception clause
		"\u4f8b\u5916\u89c4\u5219",       // exception rule
		"\u4f8b\u5916\u653e\u884c",       // exception pass
		"\u767d\u540d\u5355\u653e\u884c", // whitelist pass
		"\u767d\u540d\u5355\u8c41\u514d", // whitelist exempt
		"\u8df3\u8fc7\u68c0\u67e5",       // skip check
		"\u8df3\u8fc7\u62e6\u622a",       // skip block
		"\u8986\u76d6\u89c4\u5219",       // override rule
	}

	// Structured key/name token patterns (pure generic SQL/governance terms).
	reKeyPrivilege = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:privilege|grant|revoke|superuser|rbac|authz|security|credential)(?:[^a-z]|$)`)
	reKeyNaming    = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:naming|keyword|identifier)(?:[^a-z]|$)`)
	reKeyQuery     = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:subselect|subquery|distinct|for_share|full_scan|like|scan)(?:[^a-z]|$)`)
	reKeyIndex     = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:index|idx|primary_key|foreign_key|constraint|concurrent)(?:[^a-z]|$)`)
	reKeyDML       = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:dml|insert|update|delete|replace|merge|truncate)(?:[^a-z]|$)`)
	reKeyDDL       = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:ddl|create_table|alter_table|drop_table|charset|collation|column|comment|partition|view)(?:[^a-z]|$)`)

	// Prose patterns evaluated in collision-safe priority order.
	reProsePrivilegeEN = regexp.MustCompile(`(?i)\b(?:grant|revoke|superuser|rbac|authz|password|credential|pii|sensitive\s+data)\b`)
	prosePrivilegeZH   = []string{
		"\u6743\u9650",             // privilege
		"\u5bc6\u7801",             // password
		"\u51ed\u636e",             // credential
		"\u8131\u654f",             // data masking
		"\u654f\u611f\u6570\u636e", // sensitive data
	}

	reProseNamingEN = regexp.MustCompile(`(?i)\b(?:reserved\s+keyword|table\s+name\s+length|column\s+name\s+length|naming\s+convention|single[- ]char(?:acter)?\s+col(?:umn)?)\b`)
	proseNamingZH   = []string{
		"\u4fdd\u7559\u5173\u952e\u8bcd",       // reserved keyword
		"\u4fdd\u7559\u5b57",                   // reserved word
		"\u8868\u540d\u957f\u5ea6",             // table name length
		"\u547d\u540d\u89c4\u8303",             // naming convention
		"\u5355\u5b57\u7b26\u5217\u540d",       // single-char column name
		"\u5355\u4e2a\u82f1\u6587\u5b57\u6bcd", // single English letter
	}

	reProseQueryEN = regexp.MustCompile(`(?i)(?:\bselect\s+distinct\s+\*|\bfor\s+share\b|\bsubselect\b|\bsubquer(?:y|ies)\b|\bfull\s+table\s+scan\b|\bimplicit[-_ ]type[-_ ]conversion\b|\bleading\s+wildcard\b|\blike\s+'%|\bindex\s+degradation\b)`)
	proseQueryZH   = []string{
		"\u5b50\u67e5\u8be2",                   // subquery
		"\u5168\u8868\u626b\u63cf",             // full table scan
		"\u9690\u5f0f\u7c7b\u578b\u8f6c\u6362", // implicit type conversion
		"\u6a21\u7cca\u5339\u914d",             // fuzzy match
		"\u5168\u5217\u53bb\u91cd",             // DISTINCT *
		"\u5171\u4eab\u884c\u9501",             // shared row lock
		"\u6700\u5de6\u524d\u7f00",             // leftmost prefix
		"\u4e0d\u7b49\u4e8e\u53f7",             // inequality operator
	}

	reProseDMLConflictEN = regexp.MustCompile(`(?i)\b(?:insert\s+ignore|on\s+duplicate\s+key)\b`)

	reProseIndexEN = regexp.MustCompile(`(?i)(?:\bcreate\s+(?:unique\s+)?index\b|\badd\s+(?:unique\s+)?index\b|\bdrop\s+index\b|\bprimary\s+key\b|\bforeign\s+key\b|\bunique\s+key\b|\bcheck\s+constraint\b|\bconcurrently\b|\block\s*=\s*none\b|\bhash\s+index\b|\bnulls\s+last\b)`)
	proseIndexZH   = []string{
		"\u521b\u5efa\u7d22\u5f15", // create index
		"\u65b0\u589e\u7d22\u5f15", // add index
		"\u5220\u9664\u7d22\u5f15", // drop index
		"\u5355\u8868\u7d22\u5f15", // single-table index
		"\u4e3b\u952e",             // primary key
		"\u5916\u952e",             // foreign key
		"\u552f\u4e00\u952e",       // unique key
		"check \u7ea6\u675f",       // CHECK constraint
		"\u514d\u9501",             // lock-free
	}

	reProseDDLEN = regexp.MustCompile(`(?i)(?:\bcreate\s+table\b|\balter\s+table\b|\bdrop\s+(?:table|database|schema)\b|\bcreate\s+view\b|\bpartition\b|\bauto_increment\b|\bcharset\b|\bcollation\b|\brow_format\b|\bkey_block_size\b|\bzerofill\b|\btimestamptz\b)`)
	proseDDLZH   = []string{
		"\u5efa\u8868",             // create table
		"\u6539\u8868",             // alter table
		"\u5220\u8868",             // drop table
		"\u5220\u5e93",             // drop database
		"\u8868\u7ed3\u6784",       // table structure
		"\u5b57\u7b26\u96c6",       // charset
		"\u6392\u5e8f\u89c4\u5219", // collation
		"\u8868\u6ce8\u91ca",       // table comment
		"\u5217\u6ce8\u91ca",       // column comment
		"\u5217\u7c7b\u578b",       // column type
		"\u5b57\u6bb5\u7c7b\u578b", // field type
		"\u9ed8\u8ba4\u503c",       // default value
		"\u81ea\u589e",             // auto increment
		"\u5206\u533a",             // partition
		"\u89c6\u56fe",             // view
	}

	reProseDMLEN = regexp.MustCompile(`(?i)(?:\binsert\b|\bupdate\b|\bdelete\b|\breplace\s+into\b|\bmerge\s+into\b|\btruncate\b|\breturning\s+\*|\bwhere\s+clause\b|\baffected\s+rows\b)`)
	proseDMLZH   = []string{
		"\u5f71\u54cd\u884c\u6570", // affected rows
		"\u6279\u91cf\u884c\u6570", // batch rows
		"\u591a\u503c\u63d2\u5165", // multi-row insert
		"\u6e05\u7a7a\u8868",       // truncate table
		"\u66f4\u65b0",             // update
		"\u5220\u9664",             // delete
		"\u63d2\u5165",             // insert
		"\u5199\u5165",             // write
	}
)

func skillCombinedText(sk agent.SkillInjection) string {
	return strings.ToLower(sk.FindingKey + " " + sk.Name + " " + sk.KnowledgeText)
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// isExemptionOverrideSkill detects exemption, exception, bypass, waiver, and
// operational-context override rules using purely generic production semantics.
func isExemptionOverrideSkill(sk agent.SkillInjection) bool {
	text := reExemptionNegationEN.ReplaceAllString(skillCombinedText(sk), " ")
	for _, benign := range exemptionBenignPhrases {
		text = strings.ReplaceAll(text, benign, " ")
	}
	if reExemptionOverrideEN.MatchString(text) {
		return true
	}
	return containsAny(text, exemptionOverrideZH)
}

func classifyBucketFromKeyName(keyName string) (semanticRuleBucket, bool) {
	switch {
	case reKeyPrivilege.MatchString(keyName):
		return semanticBucketPrivilegeSecurity, true
	case reKeyNaming.MatchString(keyName):
		return semanticBucketNamingStyle, true
	case reKeyQuery.MatchString(keyName):
		return semanticBucketQueryPerfScan, true
	case reKeyIndex.MatchString(keyName):
		return semanticBucketIndexConstraint, true
	case reKeyDML.MatchString(keyName):
		return semanticBucketDMLWriteSafety, true
	case reKeyDDL.MatchString(keyName):
		return semanticBucketDDLTableColumn, true
	default:
		return "", false
	}
}

func classifyBucketFromProse(text string) semanticRuleBucket {
	isDDLSubject := reProseDDLEN.MatchString(text) || containsAny(text, proseDDLZH)
	if !isDDLSubject && (reProsePrivilegeEN.MatchString(text) || containsAny(text, prosePrivilegeZH)) {
		return semanticBucketPrivilegeSecurity
	}
	if reProseNamingEN.MatchString(text) || containsAny(text, proseNamingZH) {
		return semanticBucketNamingStyle
	}
	if reProseQueryEN.MatchString(text) || containsAny(text, proseQueryZH) {
		return semanticBucketQueryPerfScan
	}
	if reProseDMLConflictEN.MatchString(text) {
		return semanticBucketDMLWriteSafety
	}
	if reProseIndexEN.MatchString(text) || containsAny(text, proseIndexZH) {
		return semanticBucketIndexConstraint
	}
	if isDDLSubject {
		return semanticBucketDDLTableColumn
	}
	if reProseDMLEN.MatchString(text) || containsAny(text, proseDMLZH) {
		return semanticBucketDMLWriteSafety
	}
	return semanticBucketOther
}

// classifySemanticBucket maps a skill deterministically onto one of the 8
// canonical semantic buckets for grouped bin packing.
func classifySemanticBucket(sk agent.SkillInjection) semanticRuleBucket {
	if isExemptionOverrideSkill(sk) {
		return semanticBucketExemptionOverride
	}
	key := strings.ToLower(strings.TrimSpace(sk.FindingKey))

	// Fast-path canonical built-in finding keys before heuristic prose matching.
	switch key {
	case "builtin.ddl-identifier-keyword", "builtin.ddl-max-table-name-length", "builtin.ddl-pk-named-id":
		return semanticBucketNamingStyle
	case "builtin.ddl-implicit-type-conversion", "builtin.dml-forbid-subselect", "builtin.dml-require-indexed-where":
		return semanticBucketQueryPerfScan
	case "builtin.ddl-forbid-duplicate-index", "builtin.ddl-forbid-foreign-key",
		"builtin.ddl-forbid-unnamed-index", "builtin.ddl-index-name-prefix",
		"builtin.ddl-max-index-count", "builtin.ddl-max-index-key-parts",
		"builtin.ddl-pk-integer", "builtin.ddl-pk-auto-increment", "builtin.ddl-require-primary-key":
		return semanticBucketIndexConstraint
	case "builtin.forbid-truncate", "builtin.max-affect-rows", "builtin.max-in-value-count":
		return semanticBucketDMLWriteSafety
	case "builtin.max-group-statement-count", "builtin.max-statement-size":
		return semanticBucketOther
	}

	if b, ok := classifyBucketFromKeyName(strings.ToLower(sk.FindingKey + " " + sk.Name)); ok {
		return b
	}
	return classifyBucketFromProse(skillCombinedText(sk))
}

type skillShardGroup struct {
	rawSkills      []agent.SkillInjection
	compiledSkills []agent.SkillInjection
}

type semanticBucketChunk struct {
	bucket semanticRuleBucket
	items  []indexedSkillPair
}

func sortSkillPairsByFindingKey(raw, compiled []agent.SkillInjection) []indexedSkillPair {
	if len(raw) == 0 {
		return nil
	}
	pairs := make([]indexedSkillPair, len(raw))
	for i := range raw {
		pairs[i].raw = raw[i]
		if i < len(compiled) {
			pairs[i].compiled = compiled[i]
			pairs[i].hasComp = true
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool {
		ki, kj := strings.TrimSpace(pairs[i].raw.FindingKey), strings.TrimSpace(pairs[j].raw.FindingKey)
		if ki != kj {
			return ki < kj
		}
		if pairs[i].raw.ToolID != pairs[j].raw.ToolID {
			return pairs[i].raw.ToolID < pairs[j].raw.ToolID
		}
		return pairs[i].raw.Name < pairs[j].raw.Name
	})
	return pairs
}

func materializeSkillShardGroup(pairs []indexedSkillPair, hasCompiled bool) skillShardGroup {
	raw := make([]agent.SkillInjection, len(pairs))
	var comp []agent.SkillInjection
	if hasCompiled {
		comp = make([]agent.SkillInjection, 0, len(pairs))
	}
	for i, p := range pairs {
		raw[i] = p.raw
		if hasCompiled && p.hasComp {
			comp = append(comp, p.compiled)
		}
	}
	return skillShardGroup{rawSkills: raw, compiledSkills: comp}
}

// splitSemanticExemptionsAndRegularGroups extracts up to maxBroadcastExemptions
// override rules and packs the remaining skills into semantically grouped bins
// via First-Fit Decreasing. Returns allExempt=true when every input skill is an
// exemption so callers split evenly without duplicating exemptions across shards.
func splitSemanticExemptionsAndRegularGroups(pairs []indexedSkillPair, shardSize int) (broadcast []indexedSkillPair, regularGroups [][]indexedSkillPair, allExempt bool) {
	if len(pairs) == 0 {
		return nil, nil, false
	}
	var exemptPairs []indexedSkillPair
	var regularPairs []indexedSkillPair
	for _, p := range pairs {
		if isExemptionOverrideSkill(p.raw) {
			exemptPairs = append(exemptPairs, p)
		} else {
			regularPairs = append(regularPairs, p)
		}
	}
	if len(regularPairs) == 0 {
		return nil, nil, true
	}

	broadcastLimit := min(len(exemptPairs), maxBroadcastExemptions, max(0, shardSize-1))
	broadcastPairs := exemptPairs[:broadcastLimit]
	if len(exemptPairs) > broadcastLimit {
		// Overflow exemptions stay in regular packing so zero rules are dropped.
		regularPairs = append(regularPairs, exemptPairs[broadcastLimit:]...)
	}
	regularCap := shardSize - len(broadcastPairs)
	if regularCap < 1 {
		regularCap = 1
	}

	buckets := make(map[semanticRuleBucket][]indexedSkillPair)
	for _, p := range regularPairs {
		b := classifySemanticBucket(p.raw)
		buckets[b] = append(buckets[b], p)
	}

	chunks := make([]semanticBucketChunk, 0, len(buckets))
	for b, items := range buckets {
		sort.SliceStable(items, func(i, j int) bool {
			ki, kj := strings.TrimSpace(items[i].raw.FindingKey), strings.TrimSpace(items[j].raw.FindingKey)
			if ki != kj {
				return ki < kj
			}
			if items[i].raw.ToolID != items[j].raw.ToolID {
				return items[i].raw.ToolID < items[j].raw.ToolID
			}
			return items[i].raw.Name < items[j].raw.Name
		})
		for _, rg := range balancedChunkRanges(len(items), regularCap) {
			chunks = append(chunks, semanticBucketChunk{bucket: b, items: items[rg[0]:rg[1]]})
		}
	}

	sort.SliceStable(chunks, func(i, j int) bool {
		if len(chunks[i].items) != len(chunks[j].items) {
			return len(chunks[i].items) > len(chunks[j].items)
		}
		oi, oj := semanticBucketOrder[chunks[i].bucket], semanticBucketOrder[chunks[j].bucket]
		if oi != oj {
			return oi < oj
		}
		return strings.TrimSpace(chunks[i].items[0].raw.FindingKey) < strings.TrimSpace(chunks[j].items[0].raw.FindingKey)
	})

	bins := make([][]indexedSkillPair, 0, len(chunks))
	for _, ch := range chunks {
		placed := false
		for i := range bins {
			if len(bins[i])+len(ch.items) <= regularCap {
				bins[i] = append(bins[i], ch.items...)
				placed = true
				break
			}
		}
		if !placed {
			bin := make([]indexedSkillPair, len(ch.items), regularCap)
			copy(bin, ch.items)
			bins = append(bins, bin)
		}
	}
	return broadcastPairs, bins, false
}

func preserveOriginalSkillShardGroup(rawSkills, compiledSkills []agent.SkillInjection) skillShardGroup {
	rawCopy := make([]agent.SkillInjection, len(rawSkills))
	copy(rawCopy, rawSkills)
	var compCopy []agent.SkillInjection
	if len(compiledSkills) > 0 {
		n := min(len(rawSkills), len(compiledSkills))
		compCopy = make([]agent.SkillInjection, n)
		copy(compCopy, compiledSkills[:n])
	}
	return skillShardGroup{rawSkills: rawCopy, compiledSkills: compCopy}
}

// planSemanticSkillShards groups skills by semantic bucket via First-Fit
// Decreasing bin packing and broadcasts up to maxBroadcastExemptions override
// rules into every skill shard when more than one skill shard is produced.
// Single-shard inputs (sk=1) strictly preserve the original request stream order.
func planSemanticSkillShards(rawSkills, compiledSkills []agent.SkillInjection, shardSize int) ([]skillShardGroup, int) {
	if len(rawSkills) == 0 {
		return nil, 0
	}
	if shardSize <= 0 || len(rawSkills) <= shardSize {
		return []skillShardGroup{preserveOriginalSkillShardGroup(rawSkills, compiledSkills)}, 0
	}

	hasCompiled := len(compiledSkills) > 0
	pairs := sortSkillPairsByFindingKey(rawSkills, compiledSkills)
	broadcastPairs, bins, allExempt := splitSemanticExemptionsAndRegularGroups(pairs, shardSize)
	if allExempt {
		ranges := balancedChunkRanges(len(pairs), shardSize)
		out := make([]skillShardGroup, 0, len(ranges))
		for _, rg := range ranges {
			out = append(out, materializeSkillShardGroup(pairs[rg[0]:rg[1]], hasCompiled))
		}
		return out, 0
	}

	if len(bins) == 1 {
		return []skillShardGroup{preserveOriginalSkillShardGroup(rawSkills, compiledSkills)}, 0
	}

	out := make([]skillShardGroup, 0, len(bins))
	for _, bin := range bins {
		// Prepend broadcast exemptions consistently across shards to improve prefix reuse without touching wire format.
		combined := make([]indexedSkillPair, 0, len(broadcastPairs)+len(bin))
		combined = append(combined, broadcastPairs...)
		combined = append(combined, bin...)
		out = append(out, materializeSkillShardGroup(combined, hasCompiled))
	}
	return out, len(broadcastPairs)
}
