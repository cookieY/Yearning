package fingerprint

import "strings"

// reservedWords are structural reserved words preserved in anonymized output.
// Non-reserved dictionary words in expression positions are anonymized as identifiers.
var reservedWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`
select from where group by having order limit offset union all distinct as on using
join inner left right full outer cross natural straight_join lateral
asc desc nulls first last
into values value row rows set update delete insert replace merge matched when then
else end case exists not no and or xor in is null like ilike between similar
interval returning conflict do nothing duplicate key for share nowait skip locked
window partition unbounded preceding following current row
cascade restrict create alter drop truncate table view index database schema
sequence add modify change rename column constraint primary unique foreign
references check concurrently materialized temporary temp unlogged with recursive
default collate charset character engine comment
restore
`) {
		reservedWords[w] = true
	}
}

// typeWords are controlled SQL data type keywords preserved only in explicit type contexts.
var typeWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`
int integer tinyint smallint mediumint bigint decimal numeric float double real bit
boolean bool char varchar nchar nvarchar character varying national text tinytext
mediumtext longtext blob tinyblob mediumblob longblob binary varbinary json jsonb
date datetime timestamp timestamptz time timetz year enum serial smallserial bigserial
serial2 serial4 serial8 int2 int4 int8 float4 float8 uuid bytea money xml array
inet cidr macaddr macaddr8 regclass
varbit bpchar tsvector tsquery int4range int8range numrange tsrange tstzrange daterange
int4multirange int8multirange nummultirange tsmultirange tstzmultirange datemultirange
pg_lsn oid regtype regproc regprocedure regoper regoperator regnamespace regrole citext hstore
interval unsigned signed zerofill identity timezone zone
`) {
		typeWords[w] = true
	}
}

// builtinFunctions is the closed allowlist for function names visible to the model.
// Qualified or quoted user-defined functions are anonymized.
var builtinFunctions = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`
count sum avg min max total group_concat string_agg array_agg bool_and bool_or every
lower upper trim ltrim rtrim length char_length character_length substring substr
replace concat concat_ws coalesce nullif greatest least left right position strpos
abs ceil ceiling floor round trunc mod power pow sqrt exp ln log log10 sign random rand
now current_date current_time current_timestamp localtime localtimestamp
current_user session_user current_role current_catalog current_schema
date_add date_sub adddate subdate datediff date_format str_to_date date_trunc
extract age make_interval to_char to_date to_timestamp
if iif
json_extract json_value json_query json_object json_array jsonb_extract_path
jsonb_extract_path_text jsonb_array_elements jsonb_object_keys row_to_json
row_number rank dense_rank percent_rank cume_dist lag lead first_value last_value
nth_value ntile
cast convert numeric
`) {
		builtinFunctions[w] = true
	}
}

// timeUnitWords are INTERVAL/EXTRACT time units preserved verbatim in unit slots.
var timeUnitWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`
year years month months week weeks day days hour hours minute minutes
second seconds millisecond milliseconds microsecond microseconds
quarter dayofweek dayofyear isoyear isodow epoch decade century millennium
`) {
		timeUnitWords[w] = true
	}
}

// statementKindHeads are the supported statement heads for fallbackKind.
var statementKindHeads = map[string]string{
	"select": "select", "insert": "insert", "update": "update", "delete": "delete",
	"replace": "replace", "merge": "merge", "create": "create", "alter": "alter",
	"drop": "drop", "truncate": "truncate", "rename": "rename", "comment": "comment", "with": "with",
	"set": "set", "reset": "reset", "begin": "begin", "start": "start",
	"commit": "commit", "rollback": "rollback", "savepoint": "savepoint", "release": "release",
}

var controlledStorageEngines = map[string]bool{
	"archive": true, "blackhole": true, "csv": true, "federated": true,
	"innodb": true, "memory": true, "merge": true, "myisam": true,
	"ndb": true, "ndbcluster": true, "rocksdb": true,
}

var controlledCharsets = map[string]bool{
	"ascii": true, "big5": true, "binary": true, "gb18030": true, "gbk": true,
	"latin1": true, "ucs2": true, "utf8": true, "utf8mb3": true, "utf8mb4": true,
	"utf16": true, "utf16le": true, "utf32": true,
}

var controlledCollations = map[string]bool{
	"binary": true, "default": true,
	"big5_chinese_ci": true, "gb18030_chinese_ci": true, "gbk_chinese_ci": true,
	"latin1_bin": true, "latin1_general_ci": true, "latin1_swedish_ci": true,
	"utf8_bin": true, "utf8_general_ci": true, "utf8_unicode_ci": true,
	"utf8mb3_bin": true, "utf8mb3_general_ci": true, "utf8mb3_unicode_ci": true,
	"utf8mb4_bin": true, "utf8mb4_general_ci": true, "utf8mb4_unicode_ci": true,
	"utf8mb4_0900_ai_ci": true, "utf8mb4_0900_as_ci": true,
	"utf8mb4_0900_as_cs": true, "utf8mb4_0900_bin": true,
}

var controlledIndexMethods = map[string]bool{
	"btree": true, "brin": true, "gin": true, "gist": true, "hash": true,
	"hnsw": true, "ivfflat": true, "rtree": true, "spgist": true,
}

var controlledRowFormats = map[string]bool{
	"default": true, "dynamic": true, "fixed": true, "compressed": true, "redundant": true, "compact": true,
}

func isReserved(w string) bool                { return reservedWords[strings.ToLower(w)] }
func isTypeWord(w string) bool                { return typeWords[strings.ToLower(w)] }
func isBuiltinFunction(w string) bool         { return builtinFunctions[strings.ToLower(w)] }
func isTimeUnitWord(w string) bool            { return timeUnitWords[strings.ToLower(w)] }
func isControlledStorageEngine(w string) bool { return controlledStorageEngines[strings.ToLower(w)] }
func isControlledCharset(w string) bool       { return controlledCharsets[strings.ToLower(w)] }
func isControlledCollation(w string) bool     { return controlledCollations[strings.ToLower(w)] }
func isControlledIndexMethod(w string) bool   { return controlledIndexMethods[strings.ToLower(w)] }
func isControlledRowFormat(w string) bool     { return controlledRowFormats[strings.ToLower(w)] }
