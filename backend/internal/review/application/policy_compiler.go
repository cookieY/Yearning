package application

import (
	"crypto/sha256"
	"encoding/hex"
	"html"
	"sort"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

// canonicalBuiltinSkillTextHashes pins the SHA-256 digests of (name + "\x00" + knowledge_text)
// for the 50 system-seeded built-in skills in 000009/000015/000033 (zh-CN), 000034 (en-US),
// 000035 (bilingual), and 000036 (bilingual nullable-check PK exemption alignment).
// Because canonical built-in skill names and template texts are static repository constants rather than
// tenant-authored prose, SQL keywords inside their names/templates (such as "primary" in
// builtin.ddl-require-primary-key, which collides with MySQL's mandatory PRIMARY index/constraint name,
// or "column"/"table"/"index"/"order"/"limit"/"where"/"default"/"null") cannot disclose tenant catalog
// existence. User-tunable parameter values on built-in skills are still checked against c.lexical.
var canonicalBuiltinSkillTextHashes = parseCanonicalBuiltinSkillTextHashes(`
builtin.ddl-allow-create-view 96dfe9c0735c5fb225f36b5dd41101ad11b30d2c01db2174033aaebbc0167356 91fe7903b75065e58d5ce9f1579f5eda8becd2d168ebc7e4a126a7445762f1c9
builtin.ddl-allow-partition 024c17b543ec15edc8dd753ab4d80dfe40557d333dda6bbf506a0d1cf693d853 1f351616da7e2abeca1c3f8c4b558431885fa5e8b154e39847574fb1b4a0b1b6
builtin.ddl-autoincrement-init-one adbe89bdcaa24034b5364fe583a6bc607b64844536a47ccdd177de28bb710be1 2b2bace447753d62297f31de3210b41a29c824553ddefb4a984ab3c3d644b16e
builtin.ddl-autoincrement-unsigned b00cc9157fd39aa13c3c4e8a257dc56764b9e61cbecdced4e5d3f90b16ed3082 780dbbfb1f0fbf4fe9ac8eb962d6bd47772a7f6032b5f76aef910ad796205271
builtin.ddl-charset-allowlist 458b1724eabae528561c2bff1df9e4318ab790f94636a193f4ba08f16de45d3b 1f22390ffc2244285994e51ce1094282c9e46d1b45f119e50fab0dfa63063c44
builtin.ddl-collation-allowlist 68941e4ea91b6812bf15684b3d8f9aaeee664170e4f57d8062af3a69d4e7ec56 b4bd736f675ae6e5aa8272471a7e3fd6f0ad17214f5a109f35e1e882b1b525dd
builtin.ddl-column-default-check 4fa0851fdb99c0d74ee821caee5647a38c9406a0c940e976ae233c6045496c19 4f9a74f11ec88f6f0df7737d22e94b4a3333deead9d44b9cfb9c77ecbd487a15
builtin.ddl-column-nullable-check e6bc27609c88c57950d942a3714cafce229d5d18075ed66d293a7834d815a75b 98cf6d99cc55b0cf6bfb7213dd5bf9576ecf492a682db06d1207c347320db91b ff517609ae216e023c3c64aa01ab0887bbcb12e4fae7e73697f28ee9f3bb6c6d 6960d1ddaccd5945750d562fbdfde112aa6d1e83a7313a839b6266e7ec5d9811
builtin.ddl-float-double-decimal c4d64ee33648dfce806329f768f2826bafe7e8572c5bad90ccf3848181275dc9 30d8e0e37d4f82484c2f28f26e7fa216841d08823522568ac159b0d71dfe9c6d
builtin.ddl-forbid-across-db-rename 08fd2e943a8793799c6f5253add2e93f5887e503ed37621c48485bbb1fa8b806 36bdc7520e4eb69e33bab6cc4815eabbb3c88152cae9a34b279308d98e325cea
builtin.ddl-forbid-column-position-change 010a0dfe2dbf709ea37724fdf889136de9ea0da7ab1b9f5bae14318a23ae8fc2 710da01949b5fd1a4684058b413fab4b3ac6da38be91fde1ffa2a38968e1df02
builtin.ddl-forbid-column-type-change 7054de97db0dff212186a53cfa239132db6287da0462b3bf2b881f7fc53eb19b 09b4c67f7a9b103c3f94df97048f16eec1263da9f24093a97d606924cb035649
builtin.ddl-forbid-drop-database 91e9f4960c54c5ea02322c602a3905a2a7af0983b7202879f18088d0df0305b8 bc74477e5767e2935703703215e896e28fbefae63aec71c867be4003127f8ffb
builtin.ddl-forbid-drop-other e416bee39653c09fb396fd8814dee96dbc082b330ee5f0bd4a378c14f0e7c135 89c39cff30376c1fca1c593372277e562f2b25a705797d94aa8e2845d0ea3de5
builtin.ddl-forbid-drop-table 8a4f951d5335f8639716e3e3387f7a29831a5eb8d874d7504ca8cdb51b9c4549 ee5aac2870c1de58434610be705a07c57d610202efdf049f857a9bca5135b8c5
builtin.ddl-forbid-duplicate-index e2871effe5aab4e7204e3a8f8035d88df98a58dbc8ecf39525e492b9dc72403a a0e834536ddb12ace5929fd4a6a015b51aab92144caf318e1ab334c509ef89d3
builtin.ddl-forbid-foreign-key 29887f1f18de4d720a4c2c48061e538990f6cf52f4d2a11701527c21726b7016 d0739edaab72ebcce4cf67babf3a29d5103387b82cc1a6b2a5a7bf211a90a1ff
builtin.ddl-forbid-unnamed-index 7b427123927f07e6d136a9c244c953f694154766a1abb9d50c4c2220beafb7a5 b7eefdf01d1bf9f8db1757fd45fb6b7d543fd589ddcbd3a1938069411092e1d2
builtin.ddl-identifier-keyword ed2dbcb15b38f323b37e9f23279ad2151129bbe677f2be1fa3d806e9432f3e04 cb2bd2ade0cbacf33182d585365a0602917f97b4448561db4b2323c136284c2a
builtin.ddl-implicit-type-conversion 943a90aff5943c6aa0809d7c8c47fce57bac5977464f8f271288f57d27fe7056 247a6198aa9d4bec501624da179b4d0f35a6f079e01e8139dd22efc4c967bf9c
builtin.ddl-index-name-prefix 0455edf253ba2c59f043690050dc505738a19475dffabdd7116000e850a5e7a8 ccefaebbe54e836ded8c40f17a254b3caf9198f662b12fdd1e61a4530466b403
builtin.ddl-max-affect-rows 8ac0b46088b6ed9788edf7102191494ad50164bde8719b9723bf5b18a1554a14 0f070e5b3d957b03636ea360cadcf9390b02406152730640c1476584d67f66f2
builtin.ddl-max-char-length f04ef245907924e66fe1ab0d21136c4b36240926294c1f4ccd524c3555bc397f 2a63ece1bdec270dd760292324017f1464e3638613a8ec162d50fc171840d66b
builtin.ddl-max-index-count af9971e90800d40e731854c06095f7b112d24caaf567e7b765e8828542818644 8be68b732cfb71bf340ec1394f7f6b80881ac8108a4bf16472288049cda1a11c
builtin.ddl-max-index-key-parts 90b239a63820e231a9f8b3e5bdecb341d3e4c53afa5d316781cb870f161fe7e2 c26583176283a7ee47df64c7191b603904715cfe9d65ddeba4ee74eb0c2597b6
builtin.ddl-max-table-name-length 9760496ea87acdc69d90fce922eac62824dc59f06b2789eecdb92e3305bc44fe dd9d3ccb458986e9115c67107f21f8aa7c77d7b4b7e4830f9c14398803f0728b
builtin.ddl-multi-alter 8b0764c12678ed828633dc929b9def8401c92b63e0cb57318d9306270211dcf8 51afaeda30a2e8e987c62eea0942e17cceb067a317c1fbb04f38d8396d0a0004
builtin.ddl-multi-ddl ad2bd394e3eefbd4400a2a35187360c07ca02f5bd8d89efcd34babc048eb6303 83b042c74e234dbc44968bf1f63f78f41eca25ddd767679182896bb621ea0011
builtin.ddl-pk-auto-increment b407493aeecd811036fafa44aeeb5e714a81aeda03788f661b4b2ddb392cdc02 04a1e0cd6e3eb6a6672c2a4d0341d172557c6ca22d5200a723b07c17daa1808c
builtin.ddl-pk-integer e38559d9dcac87a69c87e9c128f68a6aaf34212baf50bf78507814938a2b770c 71ea87c9fc0fb23922ee97671f1ab95d113c4530dbe67144d6ced1eb57a89b20
builtin.ddl-pk-named-id 00fb7dc27feaae1b92810211c1aa31f75dc91da14c317efaf6ef313a778e37ca 0163a18c6a7d2910b2a47a43c202745c768bac79f6964c5d158e00881879c5cf
builtin.ddl-require-column-comments 4eb251414881c3fb78dac11c148b7e0a644bca1458b3f3f5d8d494be5f3d3521 0e14cfe61c80ef7e553f178e80ada3ba15816f13f6bfdc1fa21bf877647980da
builtin.ddl-require-primary-key 50b7a9b8550e6e073c11a082b9accfc10314b3308778fc67fc94ee7b2ed0a17b 01389651f3f6d85d30c4d28462719172780a7bf55f72d43fe2192cfcbe271a25
builtin.ddl-require-table-comment ab33df2119716b3b0149248024ccf4d01e8d6744e7a65eab22e33dbe9824cf23 c650bfa289a3acb86b2b9af513e0fb71949bdd3d56e849709f1f60b25c6bb462
builtin.ddl-special-type f4dfd828bc72d50ae961bacfbb7a401040b8dfde63caaf9724fa585c956a1869 8f9b9e26f8a84e8f6248d0276a0c8923d10343673233a8398d03edc29139482b
builtin.ddl-view-forbid-select-star 733f10348bf94c69add3301cf2b6ec2bc3dbf4cef3d02df2f3caaa497366d629 5981b3bbd68e783ca92a47a86a3b9386399976280154e68d9e95f124add744e8
builtin.dml-forbid-limit c4278f7067e96a59c2e794a31b16867c8a6917688d4db9565dfb022ef4ccef2f d7c714abb1ff838619a5dcbb259d6c7f026068059f88cf868642ca7754dbf0a0
builtin.dml-forbid-order-by a94a24e2d1bab2a7f66b45cc9dcce0522cd699ae20f9eb3116a0124a2b2f759a 3e54614d76e3843974dd2a4c6796be8c1c066f505eddefa6be038fd642246c1f
builtin.dml-forbid-subselect 335f0af1856b117c4e90a272efb23080709892240baed9fc23c2944713dc237e 7a52c9dbe222f40936e42446563ccc885be509f22daf4b51b41ea6f21ee2f251
builtin.dml-insert-explicit-columns f6c358f2be2d81fd64ecad3a9221d91af4be4ab76fa0c20fa612bb6edb4665d6 e94e346e677741fed390468273c411d82cb6f0584d4a42521f38783ed21a00aa
builtin.dml-insert-forbid-null 9c5c27fe7bdc389088239f61cf3980ad3fdc38cc7f5fa6cd0761561592153ae9 294ff68044113e99a62111b48e52210267d1b49b2ab642e4d07df6ffe55a1157
builtin.dml-insert-max-batch-rows 0edfae605d7a50408516070f116f83d82acf03a84d0fcca237e1c46ed30aed04 b7173c580c74a53b6693d5c3df36b9fdca8e97dfa98a0b1c4ee563fa85ba8678
builtin.dml-require-indexed-where 34673ba5e7bf6c3251581db47c78f1e76742d43eb512cd58b434b1ffa2933ece 769235206592a7845576f22ca3184f06f40ee10951793806f2eb600c08407430
builtin.dml-require-where 5c595851f0fda5d6438ec5635f2f0aa46a42c9d6c5b5c981e360e853a7433109 e24a56ee737ef81cf797257efed2e5cf0e47e5a4b94957205ff00f89b62d605c
builtin.dml-where-not-null-literal f8759916e4efb12abb829574d65394da9c1afe1d0d2fb9cd56970c50fde35b21 d452e7459f25c79831e58898d8a6af381c69c585b9968aa0fd5d0c4ce45adff1
builtin.forbid-truncate 916a7857918d87ecfc27ec81d3036e69ca3465668cb395cf8c6a08959b2142af c38f965cd389f23e1c8bc3a2f0b28542e2ea96dd67a18a041f1d8851386b471e
builtin.max-affect-rows 6009d0d87f11626719f83d7fc963279efef426851697be010670f6973814bb75 3b2d129397b14ca342465e7e7f8bf6c8364ce89362e5f032371104b0a3f60705
builtin.max-group-statement-count 191fbf13b6ef5a69edc9807a07b505c6dae581ee24bc4a45293625f7652e84eb 0ac901fb9d238d52508f79e8d165462860e73c1e38d327c8cbcb40bc069556f1
builtin.max-in-value-count a25c96839636fea68d35ef0a72d05a43178d2bbc895b1f96e657725a8caa318f 4c47d820931a130ac049351d86a62d2c103edfe3c37307d4d166f6643291697c
builtin.max-statement-size 77e731428710d5d3ba93928276f17e78946acd47b13187e78553610516bec55f 50f58648f17de9bfb39ce36697664a5fed88f2ca038d07c4f8e50b33c45cdd77
`)

func parseCanonicalBuiltinSkillTextHashes(raw string) map[string][]string {
	out := make(map[string][]string, 50)
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			out[fields[0]] = fields[1:]
		}
	}
	return out
}

func isCanonicalBuiltinSkill(name, knowledgeText string) bool {
	expected, ok := canonicalBuiltinSkillTextHashes[name]
	if !ok {
		return false
	}
	sum := sha256.Sum256([]byte(name + "\x00" + knowledgeText))
	got := hex.EncodeToString(sum[:])
	for _, h := range expected {
		if got == h {
			return true
		}
	}
	return false
}

// compiledPolicy is anonymous IR, assembled from the immutable policy snapshot
// before any renderer runs. Catalog names never enter a rendered prompt.
type compiledPolicy struct {
	skills    []agent.SkillInjection
	knowledge []*knowledge.Entry
	objects   []provider.AnonymizedObjectReference
	scope     metadataScope
}

type policyCompiler struct {
	mapper  *privacy.RunMapper
	binding *stageSchemaBinding
	index   map[policyCatalogIdentity]struct{}
	lexical []string
	out     compiledPolicy
	seen    map[string]bool
}

func compilePolicy(skills []agent.SkillInjection, entries []*knowledge.Entry,
	mapper *privacy.RunMapper, binding *stageSchemaBinding, catalog database.PolicyCatalog,
	databaseName string, prior metadataScope,
) (compiledPolicy, error) {
	failReason := func(reason string, cause error) (compiledPolicy, error) {
		return compiledPolicy{}, newPolicyCompileError(reason, cause)
	}
	if mapper == nil {
		return failReason("REVIEW_COVERAGE_INCOMPLETE", nil)
	}
	schemas, err := policyCatalogAuthorizedSchemas(binding)
	if err != nil {
		return failReason(schemaBindingFailureReason(binding), err)
	}
	index, lexical, err := validateCompletePolicyCatalog(catalog, schemas, databaseName)
	if err != nil {
		return failReason("catalog_validation_failed", err)
	}
	// RCP-20261031-POLICY-TEXT-GENERIC-COLUMN-ALLOWLIST: the text-collision lexical set excludes frozen
	// generic allowlist words of column class in the catalog (zero specificity, constituting no object-existence
	// disclosure). The exemption applies only to the text-check lexical set and must run before appending
	// mapper originals and bound schemas — statement identifiers and database names are never exempted;
	// token collision checks continue to use the full lexical set.
	exempt := genericColumnExemptionSet(catalog, databaseName)
	textLexical := exemptPolicyTextLexical(lexical, exempt)
	// SQL identities and logical aliases are also private, including names of absent objects that cannot
	// occur in the live catalog. RCP-20261101 owner ruling extension: generic column names in the submitted
	// statement itself (the 16-word allowlist such as id/name) have the exact same zero specificity as
	// same-named columns in the catalog — and are likewise exempted from text-collision checks; otherwise
	// the most common DDL shapes like create table t (id ...) would inevitably collide with the ddl-pk-named-id
	// skill text. Token collision checks (below) still use the full lexical set.
	for _, p := range mapper.Snapshot() {
		lexical = append(lexical, p.Original)
		// Statement identifiers are directly exempted against the frozen allowlist (independent of catalog hits):
		// id/name columns in submitted SQL have the same zero specificity as same-named catalog columns, and
		// stable skill names (such as builtin.ddl-index-name-prefix) inherently contain generic words. Token
		// collision checks still use the full lexical set.
		if _, generic := genericPolicyColumnNames[strings.ToLower(p.Original)]; !generic {
			textLexical = append(textLexical, p.Original)
		}
	}
	for schema := range binding.schemas {
		lexical = append(lexical, schema)
		textLexical = append(textLexical, schema)
	}
	c := &policyCompiler{mapper: mapper, binding: binding, index: index, lexical: textLexical,
		out: compiledPolicy{scope: clonePolicyMetadataScope(prior)}, seen: map[string]bool{}}
	for _, sk := range skills {
		if agent.ValidatePolicyParameters(sk.KnowledgeText, sk.Parameters) != nil {
			return failReason("policy_parameter_invalid", nil)
		}
		next := sk
		if isCanonicalBuiltinSkill(sk.Name, sk.KnowledgeText) {
			if err := c.validateParameterValues(sk.Parameters); err != nil {
				return failReason("policy_privacy_conflict", err)
			}
			next.Name = sk.Name
			next.KnowledgeText = agent.RenderParameters(sk.KnowledgeText, sk.Parameters)
		} else {
			next.Name, err = c.text(sk.Name)
			if err != nil {
				return failReason("policy_privacy_conflict", err)
			}
			next.KnowledgeText, err = c.text(agent.RenderParameters(sk.KnowledgeText, sk.Parameters))
			if err != nil {
				return failReason("policy_privacy_conflict", err)
			}
		}
		next.Parameters = nil // Rendering must not interpret compiled values a second time.
		c.out.skills = append(c.out.skills, next)
	}
	for _, entry := range entries {
		if entry == nil || agent.ValidatePolicyParameters(entry.Definition.KnowledgeText, nil) != nil {
			return failReason("policy_parameter_invalid", nil)
		}
		next := *entry
		next.Name, err = c.text(entry.Name)
		if err != nil {
			return failReason("policy_privacy_conflict", err)
		}
		next.Purpose, err = c.text(entry.Purpose)
		if err != nil {
			return failReason("policy_privacy_conflict", err)
		}
		next.Definition = entry.Definition
		next.Definition.KnowledgeText, err = c.text(entry.Definition.KnowledgeText)
		if err != nil {
			return failReason("policy_privacy_conflict", err)
		}
		c.out.knowledge = append(c.out.knowledge, &next)
	}
	if policyMapperTokenCollidesWithCatalog(mapper, lexical) {
		return failReason("policy_privacy_conflict", nil)
	}
	return c.out, nil
}

func (c *policyCompiler) validateParameterValues(params map[string]any) error {
	for _, raw := range params {
		switch v := raw.(type) {
		case string:
			if _, err := c.text(v); err != nil {
				return err
			}
		case []string:
			for _, item := range v {
				if _, err := c.text(item); err != nil {
					return err
				}
			}
		case []any:
			for _, elem := range v {
				if item, ok := elem.(string); ok {
					if _, err := c.text(item); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func (c *policyCompiler) text(value string) (string, error) {
	// Resolve typed JSON identities exactly before decoding prose. Catalog
	// names may themselves contain HTML entity syntax; decoding those names
	// would silently change the referenced physical object.
	out, err := privacy.RewritePolicyReferences(value, c.resolve)
	if err != nil {
		return "", ErrPolicyPrivacy
	}
	for i := 0; i < 8; i++ {
		decoded := html.UnescapeString(out)
		if decoded == out {
			break
		}
		out = decoded
	}
	if html.UnescapeString(out) != out || strings.Contains(out, "{{") || strings.Contains(out, "}}") || policyTextLeaksCatalogIdentifier(out, c.lexical) {
		return "", ErrPolicyPrivacy
	}
	return out, nil
}

func (c *policyCompiler) resolve(ref privacy.PolicyObjectReference) (string, error) {
	identity := policyCatalogIdentity{kind: database.PolicyCatalogKind(ref.Kind), schema: ref.Schema, relation: ref.Relation, name: ref.Name}
	switch ref.Kind {
	case privacy.PolicyReferenceSchema:
		identity.name = ref.Schema
	case privacy.PolicyReferenceTable, privacy.PolicyReferenceView:
		identity.relation = ""
		identity.name = ref.Relation
	}
	if _, ok := c.index[identity]; !ok {
		return "", ErrPolicyPrivacy
	}
	// These references have no complete, relation-aware business fact tool yet.
	// Inventory presence is privacy proof, not schema/relation/constraint
	// validity. In particular, schema_metadata requires a table and the runtime
	// contract forbids schema-wide discovery. Fail before any Provider attempt
	// rather than later promoting a model-only mandatory finding to Critical.
	if ref.Kind == privacy.PolicyReferenceSchema ||
		ref.Kind == privacy.PolicyReferenceView ||
		ref.Kind == privacy.PolicyReferenceConstraint {
		return "", ErrPolicyPrivacy
	}
	st := c.schemaToken(ref.Schema)
	if st == "" {
		return "", ErrPolicyPrivacy
	}
	c.out.scope.schemas[st] = true
	c.add(provider.AnonymizedObjectReference{Kind: "schema", Token: st, SchemaToken: st, Relation: "reference"})
	// Child references require an exact base-table parent in the same catalog.
	if _, ok := c.index[policyCatalogIdentity{kind: database.PolicyCatalogTable, schema: ref.Schema, name: ref.Relation}]; !ok {
		return "", ErrPolicyPrivacy
	}
	st, tt := c.tableTokens(ref.Schema, ref.Relation, st)
	if tt == "" {
		return "", ErrPolicyPrivacy
	}
	if c.out.scope.objects[st] == nil {
		c.out.scope.objects[st] = map[string]bool{}
	}
	c.out.scope.objects[st][tt] = true
	c.add(provider.AnonymizedObjectReference{Kind: "table", Token: tt, SchemaToken: st, Relation: "reference"})
	if ref.Kind == privacy.PolicyReferenceTable {
		return st + "." + tt, nil
	}
	token := physicalPolicyToken(c.mapper, privacy.IdentifierKind(ref.Kind), ref.Name)
	if token == "" {
		return "", ErrPolicyPrivacy
	}
	c.add(provider.AnonymizedObjectReference{Kind: string(ref.Kind), Token: token, SchemaToken: st, ParentToken: tt, Relation: "reference"})
	return st + "." + tt + "." + token, nil
}

func (c *policyCompiler) add(o provider.AnonymizedObjectReference) {
	key := o.Kind + "\x00" + o.SchemaToken + "\x00" + o.ParentToken + "\x00" + o.Token
	if !c.seen[key] {
		c.seen[key] = true
		c.out.objects = append(c.out.objects, o)
	}
}

func (c *policyCompiler) schemaToken(physical string) string {
	for _, st := range sortedPolicyKeys(c.out.scope.schemas) {
		kind, name, ok := c.mapper.Original(st)
		actual, allowed := c.binding.physicalSchema(name)
		if ok && kind == privacy.KindSchema && allowed && actual == physical {
			return st
		}
	}
	return physicalPolicyToken(c.mapper, privacy.KindSchema, physical)
}

func (c *policyCompiler) tableTokens(physical, table, st string) (string, string) {
	// Prefer a complete SQL member already authorized by bindGroupMetadata.
	// A schema edge distinguishes equal basenames; basename alone never binds a
	// table to a physical target. Exact spelling avoids guessing case semantics.
	for _, schema := range sortedPolicyObjectSchemas(c.out.scope.objects) {
		_, name, _ := c.mapper.Original(schema)
		actual, ok := c.binding.physicalSchema(name)
		if !ok || actual != physical {
			continue
		}
		for _, tt := range sortedPolicyKeys(c.out.scope.objects[schema]) {
			kind, name, ok := c.mapper.Original(tt)
			if ok && kind == privacy.KindTable && name == table {
				return schema, tt
			}
		}
	}
	return st, physicalPolicyToken(c.mapper, privacy.KindTable, table)
}

func physicalPolicyToken(m *privacy.RunMapper, kind privacy.IdentifierKind, name string) string {
	for _, p := range m.Snapshot() {
		if p.Kind == kind && p.Original == name && isPhysicalSQLScope(p.Scope) {
			return p.Token
		}
	}
	token, _ := m.ScopedToken(kind, privacy.ScopeCaseSensitive, name)
	return token
}

func sortedPolicyKeys(m map[string]bool) []string {
	out := []string{}
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
func sortedPolicyObjectSchemas(m map[string]map[string]bool) []string {
	out := []string{}
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func clonePolicyMetadataScope(prior metadataScope) metadataScope {
	out := newMetadataScope()
	for schema, allowed := range prior.schemas {
		out.schemas[schema] = allowed
	}
	for group, allowed := range prior.groups {
		out.groups[group] = allowed
	}
	for group, isDDL := range prior.ddlGroups {
		out.ddlGroups[group] = isDDL
	}
	for schema, tables := range prior.objects {
		out.objects[schema] = map[string]bool{}
		for table, allowed := range tables {
			out.objects[schema][table] = allowed
		}
	}
	return out
}
