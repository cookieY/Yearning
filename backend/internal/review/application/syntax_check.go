package application

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/pingcap/tidb/pkg/parser"

	"github.com/cookieY/YearningX/backend/internal/review/changeset"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
)

const (
	// Validate every statement directly for interactive batches up to this count.
	syntaxCheckDirectLimit = 200
	// Beyond syntaxCheckDirectLimit (bulk imports), validate each unseen normalized shape up to this cap.
	syntaxCheckMaxUniqueShapes = 500
)

type statementSyntaxValidator struct {
	profile       fingerprint.Profile
	rawSQL        []byte
	isMySQLFamily bool
	isPGFamily    bool
	mysqlParser   *parser.Parser
	seenShapes    map[string]struct{}
}

func newStatementSyntaxValidator(sql []byte, profile fingerprint.Profile) *statementSyntaxValidator {
	isMySQL := strings.EqualFold(profile.Mode, "mysql")
	isPG := strings.EqualFold(profile.Mode, "postgresql")
	var mysqlParser *parser.Parser
	if isMySQL {
		mysqlParser = parser.New()
	}
	return &statementSyntaxValidator{
		profile:       profile,
		rawSQL:        sql,
		isMySQLFamily: isMySQL,
		isPGFamily:    isPG,
		mysqlParser:   mysqlParser,
	}
}

func (v *statementSyntaxValidator) ValidateStatement(ordinal int, st changeset.Statement) error {
	return v.ValidateStatementWithLex(ordinal, st, nil)
}

func (v *statementSyntaxValidator) ValidateStatementWithLex(ordinal int, st changeset.Statement, lex *fingerprint.LexOutput) error {
	if !v.isMySQLFamily && !v.isPGFamily {
		return nil
	}
	if len(bytes.TrimSpace(st.SQL)) == 0 {
		return nil
	}
	shapeFor := func() (string, bool) {
		if lex != nil {
			return fingerprint.QuickSyntaxShapeFromTokens(lex.Tokens), true
		}
		return quickSyntaxShape(st.SQL, v.profile.Flags())
	}
	shouldValidate := ordinal <= syntaxCheckDirectLimit
	if !shouldValidate {
		if v.seenShapes == nil {
			v.seenShapes = make(map[string]struct{}, 64)
		}
		if len(v.seenShapes) < syntaxCheckMaxUniqueShapes {
			shape, ok := shapeFor()
			if !ok {
				shouldValidate = true
			} else if _, exists := v.seenShapes[shape]; !exists {
				v.seenShapes[shape] = struct{}{}
				shouldValidate = true
			}
		}
	} else if ordinal == syntaxCheckDirectLimit {
		// Seed shape map once crossing into bulk mode so subsequent duplicate rows skip redundant parses.
		if shape, ok := shapeFor(); ok {
			v.seenShapes = map[string]struct{}{shape: {}}
		}
	}
	if !shouldValidate {
		return nil
	}
	stmtText := strings.TrimSpace(string(st.SQL))
	var parseErr error
	if v.isMySQLFamily {
		parseErr = validateMySQLStatementSyntax(v.mysqlParser, stmtText)
	} else {
		parseErr = validatePostgresStatementSyntax(stmtText)
	}
	if parseErr != nil {
		line, col := byteOffsetToLineCol(v.rawSQL, st.Offset)
		detail := fmt.Sprintf(
			"SQL parse failed (syntax error or unsupported syntax in current %s parser) at line %d, col %d (offset %d, statement #%d, dialect %s): %s",
			v.profile.Mode, line, col, st.Offset, ordinal, v.profile.String(), strings.TrimSpace(parseErr.Error()),
		)
		return &domain.Error{
			Code:   domain.CodeSQLParseFailed,
			Name:   domain.ErrParseFailed.Name,
			Detail: detail,
		}
	}
	return nil
}

func mixedStatementKindsPrecheckError(firstDDL, firstDML int) error {
	return &domain.Error{
		Code: 1001,
		Name: "VALIDATION_FAILED",
		Detail: fmt.Sprintf(
			"mixed_statement_kinds: DDL (statement #%d) and DML (statement #%d) cannot be mixed in one change order; please split into separate orders",
			firstDDL, firstDML,
		),
	}
}

// countAndValidateStatements splits SQL by dialect profile, enforces batch statement count bounds,
// and validates statement syntax using the dialect-native AST parser (TiDB parser for MySQL-family
// dialects and official libpg_query for PostgreSQL-family dialects). Any syntax error fails fast
// with 2003 SQL_PARSE_FAILED before invoking AI review providers.
func (s *Services) countAndValidateStatements(sql []byte, profile fingerprint.Profile) (int, error) {
	cnt, _, _, err := s.validateStatementsAndKinds(sql, profile)
	return cnt, err
}

func (s *Services) validateStatementsAndKinds(sql []byte, profile fingerprint.Profile) (count, firstDDL, firstDML int, err error) {
	split := changeset.NewSplitter(bytes.NewReader(sql), profile, 0)
	validator := newStatementSyntaxValidator(sql, profile)
	for {
		st, done, serr := split.Next()
		if serr != nil {
			base := domain.FailureFromFingerprintCode(fingerprintFailureName(serr))
			if detail := formatSplitterFailureDetail(sql, profile, serr); detail != "" {
				return 0, 0, 0, &domain.Error{Code: base.Code, Name: base.Name, Detail: detail}
			}
			return 0, 0, 0, base
		}
		if done {
			break
		}
		count++
		if count > 100000 {
			return 0, 0, 0, domain.ErrBatchTooLarge
		}
		if verr := validator.ValidateStatement(count, st); verr != nil {
			return 0, 0, 0, verr
		}
		switch fingerprint.StatementClassOf(operationLower(st.SQL)) {
		case "ddl":
			if firstDDL == 0 {
				firstDDL = count
			}
		default:
			if firstDML == 0 {
				firstDML = count
			}
		}
	}
	return count, firstDDL, firstDML, nil
}

func validateMySQLStatementSyntax(p *parser.Parser, stmtText string) error {
	_, _, err := fingerprint.ParseMySQLAST(p, stmtText)
	return err
}

func validatePostgresStatementSyntax(stmtText string) error {
	_, err := fingerprint.ParsePostgresAST(stmtText)
	return err
}

// quickSyntaxShape tokenizes the statement using dialect-accurate lexical flags and normalizes
// literals and numbers so huge homogeneous bulk batches (e.g. 50,000 identical INSERT rows) skip
// redundant AST parses while still catching structurally distinct malformed SQL or lexing errors.
func quickSyntaxShape(stmt []byte, flags fingerprint.DialectFlags) (string, bool) {
	lex, err := fingerprint.Tokenize(stmt, flags)
	if err != nil {
		return "", false
	}
	return fingerprint.QuickSyntaxShapeFromTokens(lex.Tokens), true
}
