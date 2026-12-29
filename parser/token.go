/*
Copyright 2017 Google Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package parser

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

type ParserMode int

const (
	eofChar = 0x100

	ParserModeMysql = ParserMode(iota)
	ParserModePostgres
	ParserModeSQLite3
	ParserModeMssql
)

// The main parser function for sqldef.
// yyParserImpl holds the parse stack, and each of its values holds every type of the grammar, so a
// new parser per statement costs more than the parse itself. A parser is reusable once Parse returns.
var yyParserPool = sync.Pool{New: func() any { return &yyParserImpl{} }}

func ParseDDL(sql string, mode ParserMode) (Statement, error) {
	tokenizer := NewTokenizer(sql, mode)
	yyParser := yyParserPool.Get().(*yyParserImpl)
	result := yyParser.Parse(tokenizer)
	yyParserPool.Put(yyParser)
	if result != 0 {
		return nil, fmt.Errorf(
			"found syntax error when parsing DDL \"%s\": %v", sql, tokenizer.LastError,
		)
	}
	// yyParse returns 0 when error recovery rules are triggered, so check LastError
	if tokenizer.LastError != nil {
		return nil, fmt.Errorf(
			"found syntax error when parsing DDL \"%s\": %v", sql, tokenizer.LastError,
		)
	}
	return tokenizer.ParseTree, nil
}

// Tokenizer is the struct used to generate SQL
// tokens for the parser.
type Tokenizer struct {
	AllowComments bool
	lastChar      rune
	// lastSize is the number of bytes of lastChar in buf
	lastSize             int
	Position             int
	lastToken            string
	LastError            error
	posVarIndex          int
	ParseTree            Statement
	partialDDL           *DDL
	multi                bool
	specialComment       *Tokenizer
	mode                 ParserMode
	peeking              bool // true when peeking ahead to avoid infinite recursion
	lastIdentifierQuoted bool // true if the last scanned identifier was quoted
	hashOperators        bool // true if # starts an operator, as in PostgreSQL, and not a comment

	buf     string
	bufPos  int
	bufSize int
}

// NewTokenizer creates a new Tokenizer for a given SQL string.
func NewTokenizer(sql string, mode ParserMode) *Tokenizer {
	return &Tokenizer{
		buf:     sql,
		bufSize: len(sql),
		mode:    mode,
	}
}

// keywords maps keyword strings to their token IDs.
// Keywords marked as UNUSED are recognized but not actively used in the grammar.
//
// When adding new keywords, also add them to either the reserved_keyword or
// non_reserved_keyword grammar in parser.y. This allows the keyword to be used
// as an identifier in certain contexts.
var keywords = map[string]int{
	"accessible":             UNUSED,
	"action":                 ACTION,
	"add":                    ADD,
	"after":                  AFTER,
	"against":                AGAINST,
	"all":                    ALL,
	"alter":                  ALTER,
	"always":                 ALWAYS,
	"analyze":                ANALYZE,
	"and":                    AND,
	"array":                  ARRAY,
	"as":                     AS,
	"asc":                    ASC,
	"asensitive":             UNUSED,
	"at":                     AT,
	"auto_increment":         AUTO_INCREMENT,
	"auto_random":            AUTO_RANDOM,
	"autoincrement":          AUTOINCREMENT,
	"before":                 BEFORE,
	"begin":                  BEGIN,
	"between":                BETWEEN,
	"bigint":                 BIGINT,
	"bigserial":              BIGSERIAL,
	"binary":                 BINARY,
	"_binary":                UNDERSCORE_BINARY,
	"bit":                    BIT,
	"blob":                   BLOB,
	"bool":                   BOOL,
	"boolean":                BOOLEAN,
	"both":                   UNUSED,
	"bpchar":                 BPCHAR,
	"by":                     BY,
	"cache":                  CACHE,
	"call":                   UNUSED,
	"called":                 CALLED,
	"cascade":                CASCADE,
	"case":                   CASE,
	"cast":                   CAST,
	"change":                 UNUSED,
	"char":                   CHAR,
	"character":              CHARACTER,
	"charset":                CHARSET,
	"check":                  CHECK,
	"citext":                 CITEXT,
	"close":                  CLOSE,
	"clustered":              CLUSTERED,
	"nonclustered":           NONCLUSTERED,
	"collate":                COLLATE,
	"column":                 COLUMN,
	"columns":                COLUMNS,
	"columnstore":            COLUMNSTORE,
	"comment":                COMMENT_KEYWORD,
	"committed":              COMMITTED,
	"commit":                 COMMIT,
	"completion":             COMPLETION,
	"concurrently":           CONCURRENTLY,
	"async":                  ASYNC,
	"condition":              UNUSED,
	"constraint":             CONSTRAINT,
	"continue":               CONTINUE,
	"create":                 CREATE,
	"convert":                CONVERT,
	"cosine":                 COSINE,
	"cost":                   COST,
	"substr":                 SUBSTR,
	"substring":              SUBSTRING,
	"cross":                  CROSS,
	"current_date":           CURRENT_DATE,
	"current_time":           CURRENT_TIME,
	"current_timestamp":      CURRENT_TIMESTAMP,
	"current_user":           CURRENT_USER,
	"cursor":                 CURSOR,
	"cycle":                  CYCLE,
	"database":               DATABASE,
	"databases":              DATABASES,
	"day_hour":               UNUSED,
	"day_microsecond":        UNUSED,
	"day_minute":             UNUSED,
	"day_second":             UNUSED,
	"date":                   DATE,
	"data":                   DATA,
	"daterange":              DATERANGE,
	"datetime":               DATETIME,
	"datetime2":              DATETIME2,
	"datetimeoffset":         DATETIMEOFFSET,
	"deallocate":             DEALLOCATE,
	"dec":                    UNUSED,
	"decimal":                DECIMAL,
	"declare":                DECLARE,
	"default":                DEFAULT,
	"deferrable":             DEFERRABLE,
	"deferred":               DEFERRED,
	"definer":                DEFINER,
	"delayed":                UNUSED,
	"delete":                 DELETE,
	"desc":                   DESC,
	"describe":               DESCRIBE,
	"deterministic":          UNUSED,
	"disable":                DISABLE,
	"distance":               DISTANCE,
	"do":                     DO,
	"domain":                 DOMAIN,
	"distinct":               DISTINCT,
	"distinctrow":            UNUSED,
	"div":                    DIV,
	"double":                 DOUBLE,
	"drop":                   DROP,
	"duplicate":              DUPLICATE,
	"each":                   EACH,
	"else":                   ELSE,
	"elseif":                 UNUSED,
	"enclosed":               UNUSED,
	"end":                    END,
	"engine":                 ENGINE,
	"enable":                 ENABLE,
	"ends":                   ENDS,
	"enum":                   ENUM,
	"euclidean":              EUCLIDEAN,
	"event":                  EVENT,
	"every":                  EVERY,
	"escape":                 ESCAPE,
	"escaped":                UNUSED,
	"exclude":                EXCLUDE,
	"exists":                 EXISTS,
	"exec":                   EXEC,
	"execute":                EXECUTE,
	"except":                 EXCEPT,
	"exit":                   EXIT,
	"explain":                EXPLAIN,
	"extension":              EXTENSION,
	"expansion":              EXPANSION,
	"extract":                EXTRACT,
	"extended":               EXTENDED,
	"false":                  FALSE,
	"fetch":                  FETCH,
	"first":                  FIRST,
	"float":                  FLOAT_TYPE,
	"float4":                 UNUSED,
	"float8":                 UNUSED,
	"for":                    FOR,
	"force":                  FORCE,
	"foreign":                FOREIGN,
	"found":                  FOUND,
	"from":                   FROM,
	"full":                   FULL,
	"fulltext":               FULLTEXT,
	"function":               FUNCTION,
	"generated":              GENERATED,
	"geometry":               GEOMETRY,
	"geometrycollection":     GEOMETRYCOLLECTION,
	"get":                    UNUSED,
	"getdate":                GETDATE,
	"global":                 GLOBAL,
	"grant":                  GRANT,
	"group":                  GROUP,
	"group_concat":           GROUP_CONCAT,
	"handler":                HANDLER,
	"hash":                   HASH,
	"having":                 HAVING,
	"high_priority":          UNUSED,
	"holdlock":               HOLDLOCK,
	"hour_microsecond":       UNUSED,
	"hour_minute":            UNUSED,
	"hour_second":            UNUSED,
	"identity":               IDENTITY,
	"if":                     IF,
	"ignore":                 IGNORE,
	"immediate":              IMMEDIATE,
	"immutable":              IMMUTABLE,
	"in":                     IN,
	"include":                INCLUDE,
	"increment":              INCREMENT,
	"index":                  INDEX,
	"infile":                 UNUSED,
	"input":                  INPUT,
	"inout":                  INOUT,
	"inner":                  INNER,
	"initially":              INITIALLY,
	"insensitive":            UNUSED,
	"insert":                 INSERT,
	"instead":                INSTEAD,
	"int":                    INT,
	"int1":                   UNUSED,
	"int2":                   UNUSED,
	"int3":                   UNUSED,
	"int4":                   UNUSED,
	"int4range":              INT4RANGE,
	"int8":                   UNUSED,
	"int8range":              INT8RANGE,
	"integer":                INTEGER,
	"intersect":              INTERSECT,
	"interval":               INTERVAL,
	"into":                   INTO,
	"invoker":                INVOKER,
	"io_after_gtids":         UNUSED,
	"is":                     IS,
	"isolation":              ISOLATION,
	"inherit":                INHERIT,
	"iterate":                UNUSED,
	"join":                   JOIN,
	"json":                   JSON,
	"jsonb":                  JSONB,
	"key":                    KEY,
	"keys":                   KEYS,
	"key_block_size":         KEY_BLOCK_SIZE,
	"kill":                   UNUSED,
	"language":               LANGUAGE,
	"leakproof":              LEAKPROOF,
	"last":                   LAST,
	"lateral":                LATERAL,
	"last_insert_id":         LAST_INSERT_ID,
	"leading":                UNUSED,
	"leave":                  UNUSED,
	"left":                   LEFT,
	"less":                   LESS,
	"level":                  LEVEL,
	"like":                   LIKE,
	"limit":                  LIMIT,
	"list":                   LIST,
	"linear":                 LINEAR,
	"lines":                  UNUSED,
	"linestring":             LINESTRING,
	"load":                   UNUSED,
	"localtime":              LOCALTIME,
	"localtimestamp":         LOCALTIMESTAMP,
	"lock":                   LOCK,
	"long":                   UNUSED,
	"longblob":               LONGBLOB,
	"longtext":               LONGTEXT,
	"loop":                   UNUSED,
	"low_priority":           UNUSED,
	"m":                      M,
	"master_bind":            UNUSED,
	"match":                  MATCH,
	"materialized":           MATERIALIZED,
	"maxvalue":               MAXVALUE,
	"mediumblob":             MEDIUMBLOB,
	"mediumint":              MEDIUMINT,
	"mediumtext":             MEDIUMTEXT,
	"middleint":              UNUSED,
	"minute_microsecond":     UNUSED,
	"minute_second":          UNUSED,
	"minvalue":               MINVALUE,
	"mod":                    MOD,
	"mode":                   MODE,
	"modifies":               UNUSED,
	"money":                  MONEY,
	"multilinestring":        MULTILINESTRING,
	"multipoint":             MULTIPOINT,
	"multipolygon":           MULTIPOLYGON,
	"names":                  NAMES,
	"natural":                NATURAL,
	"nchar":                  NCHAR,
	"new":                    NEW,
	"next":                   NEXT,
	"no":                     NO,
	"nolock":                 NOLOCK,
	"none":                   NONE,
	"not":                    NOT,
	"now":                    NOW,
	"nowait":                 NOWAIT,
	"no_write_to_binlog":     UNUSED,
	"ntext":                  NTEXT,
	"null":                   NULL,
	"nulls":                  NULLS,
	"numeric":                NUMERIC,
	"numrange":               NUMRANGE,
	"nvarchar":               NVARCHAR,
	"of":                     OF,
	"offset":                 OFFSET,
	"on":                     ON,
	"only":                   ONLY,
	"open":                   OPEN,
	"optimize":               OPTIMIZE,
	"optimizer_costs":        UNUSED,
	"option":                 OPTION,
	"optionally":             UNUSED,
	"or":                     OR,
	"order":                  ORDER,
	"out":                    OUT,
	"outer":                  OUTER,
	"outfile":                UNUSED,
	"output":                 OUTPUT,
	"over":                   OVER,
	"overlaps":               OVERLAPS,
	"owned":                  OWNED,
	"owner":                  OWNER,
	"paglock":                PAGLOCK,
	"parallel":               PARALLEL,
	"parser":                 PARSER,
	"partial":                PARTIAL,
	"period":                 PERIOD,
	"partition":              PARTITION,
	"partitions":             PARTITIONS,
	"permissive":             PERMISSIVE,
	"point":                  POINT,
	"policy":                 POLICY,
	"polygon":                POLYGON,
	"pragma":                 PRAGMA,
	"precision":              PRECISION,
	"preserve":               PRESERVE,
	"primary":                PRIMARY,
	"prior":                  PRIOR,
	"privileges":             PRIVILEGES,
	"processlist":            PROCESSLIST,
	"procedure":              PROCEDURE,
	"query":                  QUERY,
	"restrictive":            RESTRICTIVE,
	"range":                  RANGE,
	"read":                   READ,
	"reads":                  UNUSED,
	"read_write":             UNUSED,
	"readuncommitted":        READUNCOMMITTED,
	"real":                   REAL,
	"recursive":              RECURSIVE,
	"references":             REFERENCES,
	"regexp":                 REGEXP,
	"release":                UNUSED,
	"rename":                 RENAME,
	"reorganize":             REORGANIZE,
	"repair":                 REPAIR,
	"repeat":                 UNUSED,
	"repeatable":             REPEATABLE,
	"replace":                REPLACE,
	"replica":                REPLICA,
	"replication":            REPLICATION,
	"require":                UNUSED,
	"resignal":               UNUSED,
	"restrict":               RESTRICT,
	"restricted":             RESTRICTED,
	"return":                 RETURN,
	"returns":                RETURNS,
	"revoke":                 REVOKE,
	"right":                  RIGHT,
	"rlike":                  REGEXP,
	"rollback":               ROLLBACK,
	"row":                    ROW,
	"rowid":                  ROWID,
	"rowlock":                ROWLOCK,
	"rows":                   ROWS,
	"safe":                   SAFE,
	"schedule":               SCHEDULE,
	"schema":                 SCHEMA,
	"schemas":                UNUSED,
	"scroll":                 SCROLL,
	"second_microsecond":     UNUSED,
	"security":               SECURITY,
	"select":                 SELECT,
	"sensitive":              UNUSED,
	"separator":              SEPARATOR,
	"sequence":               SEQUENCE,
	"serial":                 SERIAL,
	"serializable":           SERIALIZABLE,
	"session":                SESSION,
	"set":                    SET,
	"setof":                  SETOF,
	"share":                  SHARE,
	"show":                   SHOW,
	"signal":                 UNUSED,
	"signed":                 SIGNED,
	"simple":                 SIMPLE,
	"smalldatetime":          SMALLDATETIME,
	"smallint":               SMALLINT,
	"smallmoney":             SMALLMONEY,
	"smallserial":            SMALLSERIAL,
	"slave":                  SLAVE,
	"spatial":                SPATIAL,
	"specific":               UNUSED,
	"sql":                    SQL,
	"sqlexception":           SQLEXCEPTION,
	"sqlstate":               SQLSTATE,
	"sqlwarning":             SQLWARNING,
	"sql_big_result":         UNUSED,
	"sql_cache":              SQL_CACHE,
	"sql_calc_found_rows":    UNUSED,
	"sql_no_cache":           SQL_NO_CACHE,
	"sql_small_result":       UNUSED,
	"srid":                   SRID,
	"ssl":                    UNUSED,
	"stable":                 STABLE,
	"start":                  START,
	"starting":               UNUSED,
	"starts":                 STARTS,
	"statement":              STATEMENT,
	"status":                 STATUS,
	"stored":                 STORED,
	"straight_join":          STRAIGHT_JOIN,
	"strict":                 STRICT,
	"table":                  TABLE,
	"tables":                 TABLES,
	"tablock":                TABLOCK,
	"terminated":             UNUSED,
	"text":                   TEXT,
	"than":                   THAN,
	"then":                   THEN,
	"time":                   TIME,
	"timestamp":              TIMESTAMP,
	"tinyblob":               TINYBLOB,
	"tinyint":                TINYINT,
	"tinytext":               TINYTEXT,
	"to":                     TO,
	"top":                    TOP,
	"trailing":               UNUSED,
	"transaction":            TRANSACTION,
	"trigger":                TRIGGER,
	"true":                   TRUE,
	"tsrange":                TSRANGE,
	"tstzrange":              TSTZRANGE,
	"truncate":               TRUNCATE,
	"type":                   TYPE,
	"uncommitted":            UNCOMMITTED,
	"undo":                   UNUSED,
	"union":                  UNION,
	"unique":                 UNIQUE,
	"unlock":                 UNUSED,
	"unsigned":               UNSIGNED,
	"unsafe":                 UNSAFE,
	"update":                 UPDATE,
	"updlock":                UPDLOCK,
	"usage":                  UNUSED,
	"use":                    USE,
	"using":                  USING,
	"utc_date":               UTC_DATE,
	"utc_time":               UTC_TIME,
	"utc_timestamp":          UTC_TIMESTAMP,
	"uniqueidentifier":       UNIQUEIDENTIFIER,
	"uuid":                   UUID,
	"value":                  VALUE,
	"values":                 VALUES,
	"variables":              VARIABLES,
	"variadic":               VARIADIC,
	"varbinary":              VARBINARY,
	"varchar":                VARCHAR,
	"varcharacter":           UNUSED,
	"varying":                VARYING,
	"vector":                 VECTOR,
	"virtual":                VIRTUAL,
	"view":                   VIEW,
	"volatile":               VOLATILE,
	"vschema_tables":         VSCHEMA_TABLES,
	"when":                   WHEN,
	"where":                  WHERE,
	"while":                  WHILE,
	"with":                   WITH,
	"without":                WITHOUT,
	"write":                  WRITE,
	"xor":                    UNUSED,
	"year":                   YEAR,
	"year_month":             UNUSED,
	"zerofill":               ZEROFILL,
	"zone":                   ZONE,
	"::":                     TYPECAST,
	"allow_page_locks":       ALLOW_PAGE_LOCKS,
	"allow_row_locks":        ALLOW_ROW_LOCKS,
	"fillfactor":             FILLFACTOR,
	"ignore_dup_key":         IGNORE_DUP_KEY,
	"off":                    OFF,
	"pad_index":              PAD_INDEX,
	"statistics_incremental": STATISTICS_INCREMENTAL,
	"statistics_norecompute": STATISTICS_NORECOMPUTE,
	"lead":                   LEAD,
	"lag":                    LAG,
	"getutcdate":             GETUTCDATE,
	"newid":                  NEWID,
	"sysutcdatetime":         SYSUTCDATETIME,
	"newsequentialid":        NEWSEQUENTIALID,
	"openjson":               OPENJSON,
	"string_split":           STRING_SPLIT,
	"apply":                  APPLY,
	"within":                 WITHIN,
	"trim":                   TRIM,
	"try_cast":               TRY_CAST,

	// SET options for SQL Server
	"concat_null_yields_null":  CONCAT_NULL_YIELDS_NULL,
	"cursor_close_on_commit":   CURSOR_CLOSE_ON_COMMIT,
	"quoted_identifier":        QUOTED_IDENTIFIER,
	"arithabort":               ARITHABORT,
	"fmtonly":                  FMTONLY,
	"nocount":                  NOCOUNT,
	"noexec":                   NOEXEC,
	"numeric_roundabort":       NUMERIC_ROUNDABORT,
	"ansi_defaults":            ANSI_DEFAULTS,
	"ansi_null_dflt_off":       ANSI_NULL_DFLT_OFF,
	"ansi_null_dflt_on":        ANSI_NULL_DFLT_ON,
	"ansi_nulls":               ANSI_NULLS,
	"ansi_padding":             ANSI_PADDING,
	"ansi_warnings":            ANSI_WARNINGS,
	"forceplan":                FORCEPLAN,
	"showplan_all":             SHOWPLAN_ALL,
	"showplan_text":            SHOWPLAN_TEXT,
	"showplan_xml":             SHOWPLAN_XML,
	"implicit_transactions":    IMPLICIT_TRANSACTIONS,
	"remote_proc_transactions": REMOTE_PROC_TRANSACTIONS,
	"xact_abort":               XACT_ABORT,
}

// keywordStrings contains the reverse mapping of token to keyword strings
var keywordStrings = map[int]string{}

// IsKeyword returns true if the given string is a SQL keyword.
// The check is case-insensitive.
func IsKeyword(s string) bool {
	_, ok := keywords[strings.ToLower(s)]
	return ok
}

var encodeRef = map[byte]byte{
	'\x00': '0',
	'\'':   '\'',
	'"':    '"',
	'\b':   'b',
	'\n':   'n',
	'\r':   'r',
	'\t':   't',
	26:     'Z', // ctl-Z
	'\\':   '\\',
}

// sqlEncodeMap specifies how to escape binary data with '\'.
// Complies to http://dev.mysql.com/doc/refman/5.1/en/string-syntax.html
var sqlEncodeMap [256]byte

// sqlDecodeMap is the reverse of sqlEncodeMap
var sqlDecodeMap [256]byte

// dontEscape tells you if a character should not be escaped.
var dontEscape = byte(255)

func init() {
	// Convert keywords to keywordStrings
	for str, id := range keywords {
		if id == UNUSED {
			continue
		}
		keywordStrings[id] = str
	}

	// Convert encodeRef to sqlEncodeMap and sqlDecodeMap
	for i := range sqlEncodeMap {
		sqlEncodeMap[i] = dontEscape
		sqlDecodeMap[i] = dontEscape
	}
	for i := range sqlEncodeMap {
		b := byte(i)
		if to, ok := encodeRef[b]; ok {
			sqlEncodeMap[b] = to
			sqlDecodeMap[to] = b
		}
	}
}

// Lex returns the next token form the Tokenizer.
// This function is used by go yacc.
func (tkn *Tokenizer) Lex(lval *yySymType) int {
	typ, val := tkn.Scan()
	for typ == COMMENT {
		if tkn.AllowComments {
			break
		}
		typ, val = tkn.Scan()
	}
	if typ == ID {
		// For ID tokens, create an Ident with value and quoted flag
		lval.ident = NewIdent(val, tkn.lastIdentifierQuoted)
	} else {
		// For other tokens, use the str field as before
		lval.str = val
	}
	tkn.lastToken = val
	return typ
}

func (tkn *Tokenizer) getLineInfo(position int) (lineNum int, lineContent string, columnNum int) {
	lineNum = 1
	lineStart := 0

	position = min(position, len(tkn.buf))

	for i := 0; i < position && i < len(tkn.buf); i++ {
		if tkn.buf[i] == '\n' {
			lineNum++
			lineStart = i + 1
		}
	}

	// Find the end of the current line
	lineEnd := lineStart
	for lineEnd < len(tkn.buf) && tkn.buf[lineEnd] != '\n' {
		lineEnd++
	}

	// Extract the line content
	if lineStart <= len(tkn.buf) && lineEnd <= len(tkn.buf) {
		lineContent = tkn.buf[lineStart:lineEnd]
	}

	// Calculate column number (position within the line)
	columnNum = position - lineStart + 1

	return lineNum, lineContent, columnNum
}

// Error is called by go yacc if there's a parsing error.
func (tkn *Tokenizer) Error(err string) {
	var buf strings.Builder

	lineNum, lineContent, columnNum := tkn.getLineInfo(tkn.Position)

	fmt.Fprintf(&buf, "%s at line %d, column %d", err, lineNum, columnNum)

	if tkn.lastToken != "" {
		fmt.Fprintf(&buf, " near '%s'", tkn.lastToken)
	}

	if lineContent != "" {
		fmt.Fprintf(&buf, "\n  %s", lineContent)

		// Add a pointer to show the exact position
		if columnNum > 0 {
			fmt.Fprintf(&buf, "\n  %s^", strings.Repeat(" ", columnNum-1))
		}
	}

	tkn.LastError = errors.New(buf.String())

	// Try and re-sync to the next statement
	if tkn.lastChar != ';' {
		tkn.skipStatement()
	}
}

// Scan scans the tokenizer for the next token and returns
// the token type and an optional value.
func (tkn *Tokenizer) Scan() (int, string) {
	if tkn.specialComment != nil {
		// Enter specialComment scan mode.
		// for scanning such kind of comment: /*! MySQL-specific code */
		specialComment := tkn.specialComment
		tok, val := specialComment.Scan()
		if tok != 0 {
			// return the specialComment scan result as the result
			return tok, val
		}
		// leave specialComment scan mode after all stream consumed.
		tkn.specialComment = nil
	}
	if tkn.lastChar == 0 {
		tkn.next()
	}

	tkn.skipBlank()
	switch ch := tkn.lastChar; {
	case isIdentifierFirstChar(ch):
		tkn.next()
		if ch == 'X' || ch == 'x' {
			if tkn.lastChar == '\'' {
				tkn.next()
				return tkn.scanHex()
			}
		}
		if ch == 'B' || ch == 'b' {
			if tkn.lastChar == '\'' {
				tkn.next()
				return tkn.scanBitLiteral()
			}
		}
		if (ch == 'E' || ch == 'e') && tkn.lastChar == '\'' && tkn.mode == ParserModePostgres {
			tkn.next()
			return tkn.scanEscapeString()
		}
		if ch == 'N' {
			if tkn.lastChar == '\'' {
				if tkn.mode == ParserModeMssql {
					tkn.next()
					return tkn.scanString('\'', UNICODE_STRING)
				}
			}
		}
		isDbSystemVariable := false
		if ch == '@' && tkn.lastChar == '@' {
			isDbSystemVariable = true
		}
		return tkn.scanIdentifier(ch, isDbSystemVariable)
	case isAsciiDigit(ch):
		return tkn.scanNumber(false)
	case ch == ':':
		return tkn.scanBindVar()
	case ch == ';' && tkn.multi:
		return 0, ""
	default:
		tkn.next()
		switch ch {
		case eofChar:
			return 0, ""
		case '=', ',', ';', '(', ')', '[', ']', '+', '*', '%', '^', '~':
			if (tkn.mode == ParserModeMssql || tkn.mode == ParserModeSQLite3) && ch == '[' {
				return tkn.scanLiteralIdentifier(']')
			}
			if tkn.mode == ParserModePostgres && ch == '~' {
				// Check for ~~ (LIKE) and ~~* (ILIKE) pattern operators
				if tkn.lastChar == '~' {
					tkn.next()
					if tkn.lastChar == '*' {
						tkn.next()
						return PATTERN_ILIKE, ""
					}
					return PATTERN_LIKE, ""
				}
				// Check for ~* (case-insensitive regex) or ~ (regex)
				if tkn.lastChar == '*' {
					tkn.next()
					return POSIX_REGEX_CI, ""
				}
				return POSIX_REGEX, ""
			}
			return int(ch), ""
		case '&':
			if tkn.lastChar == '&' {
				tkn.next()
				return AND, ""
			}
			return int(ch), ""
		case '|':
			if tkn.lastChar == '|' {
				tkn.next()
				if tkn.mode == ParserModePostgres {
					return CONCAT, ""
				}
				return OR, ""
			}
			return int(ch), ""
		case '?':
			tkn.posVarIndex++
			return VALUE_ARG, fmt.Sprintf(":v%d", tkn.posVarIndex)
		case '.':
			if isAsciiDigit(tkn.lastChar) {
				return tkn.scanNumber(true)
			}
			return int(ch), ""
		case '/':
			switch tkn.lastChar {
			case '/':
				tkn.next()
				return tkn.scanCommentType1("//")
			case '*':
				tkn.next()
				switch tkn.lastChar {
				case '!':
					return tkn.scanCommentType2()
				default:
					return tkn.scanCommentType2OrTiDBComment()
				}
			default:
				return int(ch), ""
			}
		case '#':
			if tkn.hashOperators {
				return tkn.scanCustomOp('#')
			}
			return tkn.scanCommentType1("#")
		case '-':
			switch tkn.lastChar {
			case '-':
				tkn.next()
				return tkn.scanCommentType1("--")
			case '>':
				tkn.next()
				if tkn.lastChar == '>' {
					tkn.next()
					return JSON_UNQUOTE_EXTRACT_OP, ""
				}
				return JSON_EXTRACT_OP, ""
			}
			return int(ch), ""
		case '<':
			switch tkn.lastChar {
			case '>':
				tkn.next()
				return NE, ""
			case '<':
				tkn.next()
				return SHIFT_LEFT, ""
			case '=':
				tkn.next()
				switch tkn.lastChar {
				case '>':
					tkn.next()
					if tkn.mode == ParserModePostgres {
						// PostgreSQL user-defined operator starting with '<='
						// e.g., pgvector cosine distance: <=>
						return CUSTOM_OP, "<=>"
					}
					return NULL_SAFE_EQUAL, ""
				default:
					return LE, ""
				}
			default:
				if tkn.mode == ParserModePostgres && isOperatorChar(tkn.lastChar) {
					// PostgreSQL user-defined operator starting with '<'
					// e.g., pgvector: <->, <#>, <+>
					return tkn.scanCustomOp('<')
				}
				return int(ch), ""
			}
		case '>':
			switch tkn.lastChar {
			case '=':
				tkn.next()
				return GE, ""
			case '>':
				tkn.next()
				return SHIFT_RIGHT, ""
			default:
				return int(ch), ""
			}
		case '!':
			if tkn.mode == ParserModePostgres {
				if tkn.lastChar == '~' {
					tkn.next()
					// Check for !~~* (NOT ILIKE) and !~~ (NOT LIKE)
					if tkn.lastChar == '~' {
						tkn.next()
						if tkn.lastChar == '*' {
							tkn.next()
							return PATTERN_NOT_ILIKE, ""
						}
						return PATTERN_NOT_LIKE, ""
					}
					// Check for !~* (NOT case-insensitive regex) or !~ (NOT regex)
					if tkn.lastChar == '*' {
						tkn.next()
						return POSIX_NOT_REGEX_CI, ""
					}
					return POSIX_NOT_REGEX, ""
				}
			}
			if tkn.lastChar == '=' {
				tkn.next()
				return NE, ""
			}
			return int(ch), ""
		case '\'':
			return tkn.scanString(ch, STRING)
		case '"':
			if tkn.mode != ParserModeMysql {
				return tkn.scanLiteralIdentifier('"')
			} else {
				return tkn.scanString(ch, STRING)
			}
		case '$':
			// PostgreSQL dollar-quoted strings: $$...$$ or $tag$...$tag$
			if tkn.mode == ParserModePostgres {
				return tkn.scanDollarQuotedString()
			}
			return LEX_ERROR, string(ch)
		default:
			if tkn.mode != ParserModePostgres && ch == '`' {
				return tkn.scanLiteralIdentifier('`')
			}
			return LEX_ERROR, string(ch)
		}
	}
}

// skipStatement scans until the EOF, or end of statement is encountered.
func (tkn *Tokenizer) skipStatement() {
	ch := tkn.lastChar
	for ch != ';' && ch != eofChar {
		tkn.next()
		ch = tkn.lastChar
	}
}

func (tkn *Tokenizer) skipBlank() {
	ch := tkn.lastChar
	for ch == ' ' || ch == '\n' || ch == '\r' || ch == '\t' {
		tkn.next()
		ch = tkn.lastChar
	}
}

func (tkn *Tokenizer) scanIdentifier(firstChar rune, isDbSystemVariable bool) (int, string) {
	var buffer strings.Builder
	buffer.WriteRune(firstChar)
	for isIdentifierFirstChar(tkn.lastChar) || isAsciiDigit(tkn.lastChar) || (isDbSystemVariable && isIdentifierMetaChar(tkn.lastChar)) {
		buffer.WriteRune(tkn.lastChar)
		tkn.next()
	}
	loweredStr := strings.ToLower(buffer.String())

	// Emit AT only when followed by TIME ZONE, so "at" remains usable as an
	// ordinary identifier (it is not a reserved keyword in any dialect).
	if loweredStr == "at" && !tkn.peeking {
		if id1, id2 := tkn.peekTwoTokens(); id1 == TIME && id2 == ZONE {
			tkn.lastIdentifierQuoted = false
			return AT, loweredStr
		}
	}

	if keywordID, found := keywords[loweredStr]; found {
		// Context-aware handling for "with" keyword
		// Only peek if we're not already in a peek operation (prevents infinite recursion)
		if keywordID == WITH && !tkn.peeking {
			nextID, nextStr := tkn.peekToken()

			// If next token is DATA or NO (for "WITH NO DATA"), this is a data option
			if nextID == DATA || nextID == NO {
				return WITH_DATA_OPTION, loweredStr
			}
			// ORDINALITY is not a keyword, so "WITH ORDINALITY" after a function in FROM would
			// otherwise be indistinguishable from a table hint. A CTE named ordinality is
			// followed by "AS (" or a column list instead.
			if tkn.mode == ParserModePostgres && nextID == ID && strings.EqualFold(nextStr, "ordinality") {
				next := tkn.peekTokens(3)
				if !next[0].quoted && next[1].id != '(' && (next[1].id != AS || next[2].id != '(') {
					return WITH_ORDINALITY, loweredStr
				}
			}
		}

		// PostgreSQL treats KEY as a non-reserved keyword usable as an unquoted
		// column name. Surface a distinct PG_KEY token so the grammar can accept
		// `key text NOT NULL` without colliding with MySQL's inline `KEY idx_name (col)`.
		if keywordID == KEY && tkn.mode == ParserModePostgres {
			return PG_KEY, loweredStr
		}

		// PostgreSQL treats `comment` as a non-reserved keyword usable as an
		// unquoted column name. Surface a distinct PG_COMMENT token so the
		// grammar can accept it as an identifier — except when followed by ON,
		// which starts a `COMMENT ON ...` statement that needs COMMENT_KEYWORD.
		if keywordID == COMMENT_KEYWORD && tkn.mode == ParserModePostgres && !tkn.peeking {
			if id1, _ := tkn.peekToken(); id1 != ON {
				return PG_COMMENT, loweredStr
			}
		}

		// mode() is PostgreSQL's ordered-set aggregate. Lexing it as an identifier lets the grammar
		// parse it as a function call without a conflict with MODE as a column name. This also
		// applies while peeking, so a lookahead sees the same token.
		if keywordID == MODE && tkn.mode == ParserModePostgres {
			if id1, _ := tkn.peekToken(); id1 == '(' {
				tkn.lastIdentifierQuoted = false
				return ID, loweredStr
			}
		}

		// LATERAL is only supported for PostgreSQL, so other dialects keep it usable as an identifier
		if keywordID == LATERAL && tkn.mode != ParserModePostgres {
			tkn.lastIdentifierQuoted = false
			return ID, loweredStr
		}

		// UNUSED words are MySQL keywords that PostgreSQL does not reserve (e.g. year_month),
		// so lex them as plain identifiers there. BOTH, LEADING and TRAILING are the exceptions.
		if keywordID == UNUSED && tkn.mode == ParserModePostgres &&
			loweredStr != "both" && loweredStr != "leading" && loweredStr != "trailing" {
			tkn.lastIdentifierQuoted = false
			return ID, loweredStr
		}

		// keyword is case-insensitive
		return keywordID, loweredStr
	}

	// dual must always be case-insensitive
	if loweredStr == "dual" {
		tkn.lastIdentifierQuoted = false
		return ID, loweredStr
	}

	// others are case-sensitive (unquoted identifiers)
	tkn.lastIdentifierQuoted = false
	return ID, buffer.String()
}

func (tkn *Tokenizer) scanHex() (int, string) {
	var buffer strings.Builder
	tkn.scanMantissa(16, &buffer)
	if tkn.lastChar != '\'' {
		return LEX_ERROR, buffer.String()
	}
	tkn.next()
	if tkn.mode == ParserModePostgres {
		// In PostgreSQL x'1F' is a bit-string literal (4 bits/digit), not a byte
		// string, so emit a BIT_LITERAL to share the b'...' path.
		return BIT_LITERAL, hexToBits(buffer.String())
	}
	if buffer.Len()%2 != 0 {
		return LEX_ERROR, buffer.String()
	}
	return HEX, buffer.String()
}

// hexToBits expands hex digits to binary, 4 bits per digit ("1F" -> "00011111").
// Input must be hex digits only (guaranteed by scanMantissa).
func hexToBits(hex string) string {
	var buffer strings.Builder
	buffer.Grow(len(hex) * 4)
	for i := 0; i < len(hex); i++ {
		v := digitVal(rune(hex[i]))
		for shift := 3; shift >= 0; shift-- {
			if v&(1<<shift) != 0 {
				buffer.WriteByte('1')
			} else {
				buffer.WriteByte('0')
			}
		}
	}
	return buffer.String()
}

func (tkn *Tokenizer) scanBitLiteral() (int, string) {
	var buffer strings.Builder
	tkn.scanMantissa(2, &buffer)
	if tkn.lastChar != '\'' {
		return LEX_ERROR, buffer.String()
	}
	tkn.next()
	return BIT_LITERAL, buffer.String()
}

func (tkn *Tokenizer) scanLiteralIdentifier(sepChar rune) (int, string) {
	var buffer strings.Builder
	backTickSeen := false
	for {
		if backTickSeen {
			if tkn.lastChar != sepChar {
				break
			}
			backTickSeen = false
			buffer.WriteRune(sepChar)
			tkn.next()
			continue
		}
		// The previous char was not a backtick.
		switch tkn.lastChar {
		case sepChar:
			backTickSeen = true
		case eofChar:
			// Premature EOF.
			return LEX_ERROR, buffer.String()
		default:
			buffer.WriteRune(tkn.lastChar)
		}
		tkn.next()
	}
	if buffer.Len() == 0 {
		return LEX_ERROR, buffer.String()
	}
	// Literal identifiers are quoted
	tkn.lastIdentifierQuoted = true
	return ID, buffer.String()
}

func (tkn *Tokenizer) scanBindVar() (int, string) {
	var buffer strings.Builder
	buffer.WriteRune(tkn.lastChar)
	token := VALUE_ARG
	tkn.next()
	if tkn.lastChar == ':' {
		if tkn.mode == ParserModePostgres {
			buffer.WriteRune(tkn.lastChar)
			tkn.next()
			return TYPECAST, buffer.String()
		}
		token = LIST_ARG
		buffer.WriteRune(tkn.lastChar)
		tkn.next()
	}
	if !isIdentifierFirstChar(tkn.lastChar) {
		return LEX_ERROR, buffer.String()
	}
	for isIdentifierFirstChar(tkn.lastChar) || isAsciiDigit(tkn.lastChar) || tkn.lastChar == '.' {
		buffer.WriteRune(tkn.lastChar)
		tkn.next()
	}
	return token, buffer.String()
}

func (tkn *Tokenizer) scanMantissa(base int, buffer *strings.Builder) {
	for digitVal(tkn.lastChar) < base {
		tkn.consumeNext(buffer)
	}
}

func (tkn *Tokenizer) scanNumber(seenDecimalPoint bool) (int, string) {
	token := INTEGRAL
	var buffer strings.Builder
	if seenDecimalPoint {
		token = FLOAT
		buffer.WriteByte('.')
		tkn.scanMantissa(10, &buffer)
		goto exponent
	}

	// 0x construct.
	if tkn.lastChar == '0' {
		tkn.consumeNext(&buffer)
		if tkn.lastChar == 'x' || tkn.lastChar == 'X' {
			token = HEXNUM
			tkn.consumeNext(&buffer)
			tkn.scanMantissa(16, &buffer)
			goto exit
		}
	}

	tkn.scanMantissa(10, &buffer)

	if tkn.lastChar == '.' {
		token = FLOAT
		tkn.consumeNext(&buffer)
		tkn.scanMantissa(10, &buffer)
	}

exponent:
	if tkn.lastChar == 'e' || tkn.lastChar == 'E' {
		token = FLOAT
		tkn.consumeNext(&buffer)
		if tkn.lastChar == '+' || tkn.lastChar == '-' {
			tkn.consumeNext(&buffer)
		}
		tkn.scanMantissa(10, &buffer)
	}

exit:
	// A letter cannot immediately follow a number.
	if isIdentifierFirstChar(tkn.lastChar) {
		return LEX_ERROR, buffer.String()
	}

	return token, buffer.String()
}

func (tkn *Tokenizer) scanString(delim rune, typ int) (int, string) {
	if tkn.mode != ParserModeMysql {
		return tkn.scanStandardString(typ)
	}
	var buffer strings.Builder
	for {
		ch := tkn.lastChar
		if ch == eofChar {
			// Unterminated string.
			return LEX_ERROR, buffer.String()
		}

		if ch != delim && ch != '\\' {
			buffer.WriteRune(ch)

			start := tkn.bufPos
			delimByte := byte(delim)
			for ; tkn.bufPos < tkn.bufSize; tkn.bufPos++ {
				b := tkn.buf[tkn.bufPos]
				if b == delimByte || b == '\\' {
					break
				}
			}

			buffer.WriteString(tkn.buf[start:tkn.bufPos])
			tkn.Position += (tkn.bufPos - start)

			if tkn.bufPos >= tkn.bufSize {
				// Reached the end of the buffer without finding a delim or
				// escape character.
				tkn.next()
				continue
			}

			tkn.next()
			continue
		}
		tkn.next()

		if ch == '\\' {
			if tkn.lastChar == eofChar {
				// String terminates mid escape character.
				return LEX_ERROR, buffer.String()
			}
			if decodedChar := sqlDecodeMap[byte(tkn.lastChar)]; decodedChar == dontEscape {
				ch = tkn.lastChar
			} else {
				ch = rune(decodedChar)
			}

		} else if ch == delim && tkn.lastChar != delim {
			// Correctly terminated string, which is not a double delim.
			break
		}

		buffer.WriteRune(ch)
		tkn.next()
	}

	return typ, buffer.String()
}

// scanStandardString scans a string literal of the SQL standard, where only a doubled quote
// stands for one quote
func (tkn *Tokenizer) scanStandardString(typ int) (int, string) {
	var buffer strings.Builder
	for {
		switch tkn.lastChar {
		case eofChar:
			return LEX_ERROR, buffer.String()
		case '\'':
			tkn.next()
			if tkn.lastChar != '\'' {
				return typ, buffer.String()
			}
		}
		buffer.WriteRune(tkn.lastChar)
		tkn.next()
	}
}

// scanEscapeString scans a PostgreSQL escape string constant (E'...'), whose backslash escapes are
// those of C. An octal or hexadecimal escape gives a byte, and a Unicode escape gives a character.
func (tkn *Tokenizer) scanEscapeString() (int, string) {
	var buffer strings.Builder
	for {
		switch tkn.lastChar {
		case eofChar:
			return LEX_ERROR, buffer.String()
		case '\'':
			tkn.next()
			if tkn.lastChar != '\'' {
				return STRING, buffer.String()
			}
		case '\\':
			tkn.next()
			switch esc := tkn.lastChar; esc {
			case eofChar:
				return LEX_ERROR, buffer.String()
			case 'b':
				buffer.WriteByte('\b')
			case 'f':
				buffer.WriteByte('\f')
			case 'n':
				buffer.WriteByte('\n')
			case 'r':
				buffer.WriteByte('\r')
			case 't':
				buffer.WriteByte('\t')
			case '0', '1', '2', '3', '4', '5', '6', '7':
				// PostgreSQL rejects a NUL in a string
				code, _ := tkn.scanEscapeCode(8, 1, 3)
				if byte(code) == 0 {
					return LEX_ERROR, buffer.String()
				}
				buffer.WriteByte(byte(code))
				continue
			case 'x':
				tkn.next()
				if code, ok := tkn.scanEscapeCode(16, 1, 2); ok {
					if code == 0 {
						return LEX_ERROR, buffer.String()
					}
					buffer.WriteByte(byte(code))
				} else {
					buffer.WriteByte('x')
				}
				continue
			case 'u', 'U':
				tkn.next()
				r, ok := tkn.scanUnicodeEscape(esc)
				if !ok || r == 0 {
					return LEX_ERROR, buffer.String()
				}
				buffer.WriteRune(r)
				continue
			default:
				buffer.WriteRune(esc)
			}
			tkn.next()
			continue
		}
		buffer.WriteRune(tkn.lastChar)
		tkn.next()
	}
}

// scanUnicodeEscape reads the digits of a \uXXXX or \UXXXXXXXX escape, and the low surrogate that
// follows a high one
func (tkn *Tokenizer) scanUnicodeEscape(esc rune) (rune, bool) {
	digits := 4
	if esc == 'U' {
		digits = 8
	}
	code, ok := tkn.scanEscapeCode(16, digits, digits)
	if !ok || !utf16.IsSurrogate(code) {
		return code, ok && utf8.ValidRune(code)
	}
	if tkn.lastChar != '\\' {
		return 0, false
	}
	tkn.next()
	if next := tkn.lastChar; next == 'u' || next == 'U' {
		tkn.next()
		digits = 4
		if next == 'U' {
			digits = 8
		}
		if low, ok := tkn.scanEscapeCode(16, digits, digits); ok {
			if r := utf16.DecodeRune(code, low); r != utf8.RuneError {
				return r, true
			}
		}
	}
	return 0, false
}

// scanEscapeCode reads from min to max digits of a character code in base
func (tkn *Tokenizer) scanEscapeCode(base int, minDigits int, maxDigits int) (rune, bool) {
	var code rune
	n := 0
	for ; n < maxDigits; n++ {
		d := digitVal(tkn.lastChar)
		if d >= base {
			break
		}
		code = code*rune(base) + rune(d)
		tkn.next()
	}
	return code, n >= minDigits
}

// scanDollarQuotedString scans a PostgreSQL dollar-quoted string.
// Supports both $$...$$ and $tag$...$tag$ styles.
func (tkn *Tokenizer) scanDollarQuotedString() (int, string) {
	var buffer strings.Builder

	// Build the opening delimiter (already consumed the first $)
	var delimiter strings.Builder
	delimiter.WriteByte('$')

	// Check if it's $$ or $tag$
	if tkn.lastChar == '$' {
		// Simple $$ delimiter
		delimiter.WriteByte('$')
		tkn.next()
	} else if isIdentifierFirstChar(tkn.lastChar) || isAsciiDigit(tkn.lastChar) {
		// Tagged $tag$ delimiter
		for isIdentifierFirstChar(tkn.lastChar) || isAsciiDigit(tkn.lastChar) {
			delimiter.WriteRune(tkn.lastChar)
			tkn.next()
		}
		if tkn.lastChar != '$' {
			return LEX_ERROR, delimiter.String()
		}
		delimiter.WriteByte('$')
		tkn.next()
	} else {
		return LEX_ERROR, "$"
	}

	delimStr := delimiter.String()

	// Scan until we find the closing delimiter
	for {
		if tkn.lastChar == eofChar {
			return LEX_ERROR, buffer.String()
		}

		if tkn.lastChar == '$' {
			// Check if this is the start of the closing delimiter
			savedPos := tkn.bufPos
			savedChar, savedSize := tkn.lastChar, tkn.lastSize
			savedPosition := tkn.Position

			var potentialDelim strings.Builder
			potentialDelim.WriteByte('$')
			tkn.next()

			for isIdentifierFirstChar(tkn.lastChar) || isAsciiDigit(tkn.lastChar) {
				potentialDelim.WriteRune(tkn.lastChar)
				tkn.next()
			}

			if tkn.lastChar == '$' {
				potentialDelim.WriteByte('$')
				tkn.next()

				if potentialDelim.String() == delimStr {
					// Found the closing delimiter
					return STRING, buffer.String()
				}
			}

			// Not the closing delimiter, restore and include in content
			buffer.WriteString(potentialDelim.String()[:potentialDelim.Len()-1])
			tkn.bufPos = savedPos
			tkn.lastChar, tkn.lastSize = savedChar, savedSize
			tkn.Position = savedPosition
			buffer.WriteRune(tkn.lastChar)
			tkn.next()
		} else {
			buffer.WriteRune(tkn.lastChar)
			tkn.next()
		}
	}
}

func (tkn *Tokenizer) scanCommentType1(prefix string) (int, string) {
	var buffer strings.Builder
	buffer.WriteString(prefix)
	for tkn.lastChar != eofChar {
		if tkn.lastChar == '\n' {
			tkn.consumeNext(&buffer)
			break
		}
		tkn.consumeNext(&buffer)
	}
	return COMMENT, buffer.String()
}

func (tkn *Tokenizer) scanCommentType2() (int, string) {
	var buffer strings.Builder
	buffer.WriteString("/*!")
	tkn.next()
	for {
		if tkn.lastChar == '*' {
			tkn.consumeNext(&buffer)
			if tkn.lastChar == '/' {
				tkn.consumeNext(&buffer)
				break
			}
			continue
		}
		if tkn.lastChar == eofChar {
			return LEX_ERROR, buffer.String()
		}
		tkn.consumeNext(&buffer)
	}
	_, sql := extractMysqlComment(buffer.String())
	tkn.specialComment = NewTokenizer(sql, tkn.mode)
	return tkn.Scan()
}

// scanCommentType2OrTiDBComment reads a block comment and checks if it's a
// TiDB-specific comment like /*T![auto_rand] AUTO_RANDOM(5) */.
// If so, the inner SQL is expanded into the token stream via specialComment.
func (tkn *Tokenizer) scanCommentType2OrTiDBComment() (int, string) {
	var buffer strings.Builder
	buffer.WriteString("/*")
	for {
		if tkn.lastChar == '*' {
			tkn.consumeNext(&buffer)
			if tkn.lastChar == '/' {
				tkn.consumeNext(&buffer)
				break
			}
			continue
		}
		if tkn.lastChar == eofChar {
			return LEX_ERROR, buffer.String()
		}
		tkn.consumeNext(&buffer)
	}
	comment := buffer.String()
	if innerSQL, ok := extractTiDBComment(comment); ok {
		tkn.specialComment = NewTokenizer(innerSQL, tkn.mode)
		return tkn.Scan()
	}

	return COMMENT, comment
}

// extractTiDBComment extracts the SQL from a TiDB-specific comment.
// Two formats are supported:
//   - /*T![feature_name] SQL */ — feature-gated (e.g. auto_rand, clustered_index)
//   - /*T! SQL */               — ungated (e.g. SHARD_ROW_ID_BITS, PRE_SPLIT_REGIONS)
func extractTiDBComment(comment string) (string, bool) {
	inner := comment[2 : len(comment)-2] // strip /* and */
	if !strings.HasPrefix(inner, "T!") {
		return "", false
	}

	// Ungated form: /*T! SQL */
	if !strings.HasPrefix(inner, "T![") {
		sql := strings.TrimSpace(inner[2:])
		if sql == "" {
			return "", false
		}
		return sql, true
	}

	// Feature-gated form: /*T![feature_name] SQL */
	closeBracket := strings.Index(inner, "]")
	if closeBracket == -1 {
		return "", false
	}
	feature := inner[3:closeBracket]
	switch feature {
	case "auto_rand", "auto_id_cache":
		// Supported features: expand the inner SQL into the token stream
	default:
		// Unsupported features (e.g. clustered_index): ignore
		return "", false
	}
	sql := strings.TrimSpace(inner[closeBracket+1:])
	return sql, true
}

func (tkn *Tokenizer) consumeNext(buffer *strings.Builder) {
	if tkn.lastChar == eofChar {
		// This should never happen.
		panic("unexpected EOF")
	}
	buffer.WriteRune(tkn.lastChar)
	tkn.next()
}

func (tkn *Tokenizer) next() {
	if tkn.bufPos >= tkn.bufSize {
		if tkn.lastChar != eofChar {
			tkn.Position++
			tkn.lastChar = eofChar
		}
	} else {
		r, size := utf8.DecodeRuneInString(tkn.buf[tkn.bufPos:])
		tkn.Position += size
		tkn.lastChar = r
		tkn.lastSize = size
		tkn.bufPos += size
	}
}

// offset returns the byte offset of the character the tokenizer has read ahead, which is where the
// last token scanned ends
func (tkn *Tokenizer) offset() int {
	if tkn.lastChar == eofChar {
		return tkn.Position - 1
	}
	return tkn.Position - tkn.lastSize
}

// scanSkippingComments wraps Scan the same way Lex does: SQL comments never
// count as the "next" token unless AllowComments is set (currently never true
// in this codebase). Peek callers must use this so a lookahead across a
// `/* ... */` or `-- ...` sees the same token stream the parser will see.
func (tkn *Tokenizer) scanSkippingComments() (int, string) {
	typ, val := tkn.Scan()
	for typ == COMMENT && !tkn.AllowComments {
		typ, val = tkn.Scan()
	}
	return typ, val
}

// peekToken peeks ahead to determine the next token
// without consuming any characters. This is used for context-aware tokenization.
func (tkn *Tokenizer) peekToken() (int, string) {
	// Save current state and restore on exit
	savedLastChar, savedLastSize := tkn.lastChar, tkn.lastSize
	savedPosition := tkn.Position
	savedBufPos := tkn.bufPos
	savedPeeking := tkn.peeking
	savedSpecialComment := tkn.specialComment

	defer func() {
		tkn.peeking = savedPeeking
		tkn.specialComment = savedSpecialComment
		tkn.lastChar, tkn.lastSize = savedLastChar, savedLastSize
		tkn.Position = savedPosition
		tkn.bufPos = savedBufPos
	}()

	// Set peeking flag to prevent infinite recursion
	tkn.peeking = true
	return tkn.scanSkippingComments()
}

type peekedToken struct {
	id     int
	quoted bool
}

// peekTokens returns the next n tokens without consuming input.
func (tkn *Tokenizer) peekTokens(n int) []peekedToken {
	savedLastChar, savedLastSize := tkn.lastChar, tkn.lastSize
	savedPosition := tkn.Position
	savedBufPos := tkn.bufPos
	savedPeeking := tkn.peeking
	savedSpecialComment := tkn.specialComment
	savedQuoted := tkn.lastIdentifierQuoted

	defer func() {
		tkn.peeking = savedPeeking
		tkn.specialComment = savedSpecialComment
		tkn.lastChar, tkn.lastSize = savedLastChar, savedLastSize
		tkn.Position = savedPosition
		tkn.bufPos = savedBufPos
		tkn.lastIdentifierQuoted = savedQuoted
	}()

	tkn.peeking = true
	tokens := make([]peekedToken, n)
	for i := range tokens {
		tokens[i].id, _ = tkn.scanSkippingComments()
		tokens[i].quoted = tkn.lastIdentifierQuoted
	}
	return tokens
}

// peekTwoTokens returns the IDs of the next two tokens without consuming input.
func (tkn *Tokenizer) peekTwoTokens() (int, int) {
	next := tkn.peekTokens(2)
	return next[0].id, next[1].id
}

// extractMysqlComment extracts the version and SQL from a comment-only query
// such as /*!50708 sql here */
func extractMysqlComment(sql string) (version string, innerSQL string) {
	sql = sql[3 : len(sql)-2]

	digitCount := 0
	endOfVersionIndex := strings.IndexFunc(sql, func(c rune) bool {
		digitCount++
		return !isAsciiDigit(c) || digitCount == 6
	})
	if endOfVersionIndex < 0 {
		return sql, ""
	}
	version = sql[0:endOfVersionIndex]
	innerSQL = strings.TrimFunc(sql[endOfVersionIndex:], unicode.IsSpace)

	return version, innerSQL
}

func isIdentifierFirstChar(ch rune) bool {
	return 'a' <= ch && ch <= 'z' || 'A' <= ch && ch <= 'Z' || ch == '_' || ch == '@'
}

func isIdentifierMetaChar(ch rune) bool {
	return ch == '.' || ch == '\'' || ch == '"' || ch == '`'
}

func isAsciiDigit(ch rune) bool {
	return '0' <= ch && ch <= '9'
}

func digitVal(ch rune) int {
	switch {
	case '0' <= ch && ch <= '9':
		return int(ch) - '0'
	case 'a' <= ch && ch <= 'f':
		return int(ch) - 'a' + 10
	case 'A' <= ch && ch <= 'F':
		return int(ch) - 'A' + 10
	}
	return 16 // larger than any legal digit val
}

// isOperatorChar returns true if ch is a valid PostgreSQL operator character.
// PostgreSQL allows: + - * / < > = ~ ! @ # % ^ & | ` ?
func isOperatorChar(ch rune) bool {
	switch ch {
	case '+', '-', '*', '/', '<', '>', '=', '~', '!', '@', '#', '%', '^', '&', '|', '`', '?':
		return true
	}
	return false
}

// isSpecialOperatorChar returns true if ch is a "special" operator character.
// Multi-char operators ending in + or - must contain at least one of these.
func isSpecialOperatorChar(ch rune) bool {
	switch ch {
	case '~', '!', '@', '#', '%', '^', '&', '|', '`', '?':
		return true
	}
	return false
}

// scanCustomOp scans a PostgreSQL user-defined operator starting with the given character.
// Called after the first character has been consumed and we've confirmed the next char is a valid operator char.
//
// PostgreSQL operator rules:
// - Cannot contain -- or /* (comment sequences)
// - Multi-char operators ending in + or - must contain at least one of: ~ ! @ # % ^ & | ` ?
func (tkn *Tokenizer) scanCustomOp(firstChar rune) (int, string) {
	var buffer strings.Builder
	buffer.WriteRune(firstChar)

	hasSpecialChar := isSpecialOperatorChar(firstChar)
	prevChar := firstChar

	// Consume operator characters
	for isOperatorChar(tkn.lastChar) {
		ch := tkn.lastChar

		// Check for prohibited comment sequences: -- and /*
		if (prevChar == '-' && ch == '-') || (prevChar == '/' && ch == '*') {
			// Put back this character and return what we have so far (minus the prev char)
			// This is tricky - for now, return a lex error for invalid operators
			return LEX_ERROR, buffer.String()
		}

		if isSpecialOperatorChar(ch) {
			hasSpecialChar = true
		}

		buffer.WriteRune(ch)
		prevChar = ch
		tkn.next()
	}

	op := buffer.String()

	// Multi-char operators ending in + or - must contain a special char
	if len(op) > 1 {
		lastChar := op[len(op)-1]
		if (lastChar == '+' || lastChar == '-') && !hasSpecialChar {
			return LEX_ERROR, op
		}
	}

	return CUSTOM_OP, op
}

// sqlToken is a token with its position in the SQL
type sqlToken struct {
	typ        int
	val        string // folded to lower case unless quoted, or the contents of a literal
	quoted     bool
	start, end int
}

// scanTokens returns the tokens of the SQL, with its comments. Those in a version comment of MySQL
// all have the position of the comment.
func scanTokens(sql string, mode ParserMode) []sqlToken {
	var tokens []sqlToken
	tkn := NewTokenizer(sql, mode)
	tkn.hashOperators = mode == ParserModePostgres
	end := 0
	for {
		typ, val := tkn.Scan()
		if typ == 0 {
			return tokens
		}
		token := sqlToken{typ: typ, val: val, quoted: typ == ID && tkn.lastIdentifierQuoted, start: end, end: tkn.offset()}
		if token.end > end {
			token.start = len(sql) - len(strings.TrimLeft(sql[end:], " \n\r\t"))
		}
		if !token.quoted && typ != STRING {
			token.val = strings.ToLower(val)
		}
		tokens = append(tokens, token)
		end = token.end
	}
}

var commentLine = regexp.MustCompile("(?m)^--.*")

// StripCommentLines removes the lines that are comments, but not those of a literal that look like one
func StripCommentLines(sql string, mode ParserMode) string {
	lines := commentLine.FindAllStringIndex(sql, -1)
	if len(lines) == 0 {
		return sql
	}
	var stripped strings.Builder
	written := 0
	for _, token := range scanTokens(sql, mode) {
		text := sql[token.start:token.end]
		versionComment := strings.HasPrefix(text, "/*!") || strings.HasPrefix(text, "/*T!")
		if token.typ == COMMENT || token.typ == LEX_ERROR || versionComment {
			continue
		}
		for len(lines) > 0 && lines[0][0] <= token.start {
			stripped.WriteString(sql[written:lines[0][0]])
			written = lines[0][1]
			lines = lines[1:]
		}
		for len(lines) > 0 && lines[0][0] < token.end {
			lines = lines[1:]
		}
	}
	for _, line := range lines {
		stripped.WriteString(sql[written:line[0]])
		written = line[1]
	}
	stripped.WriteString(sql[written:])
	return stripped.String()
}

// CreateOrReplace returns a CREATE statement as CREATE OR REPLACE
func CreateOrReplace(sql string, mode ParserMode) string {
	tkn := NewTokenizer(sql, mode)
	typ, _ := tkn.scanSkippingComments()
	if typ != CREATE {
		panic(fmt.Sprintf("not a CREATE statement: %s", sql))
	}
	end := tkn.offset()
	if typ, _ := tkn.scanSkippingComments(); typ == OR {
		return sql
	}
	return sql[:end] + " OR REPLACE" + sql[end:]
}

// EndsWithLineComment reports whether a statement ends with a comment that runs to the end of the
// line, such as -- or #, which would take in anything written after it on the same line
func EndsWithLineComment(sql string, mode ParserMode) bool {
	tkn := NewTokenizer(sql, mode)
	lastType, lastValue := 0, ""
	for {
		typ, val := tkn.Scan()
		if typ == 0 || typ == LEX_ERROR {
			break
		}
		lastType, lastValue = typ, val
	}
	return lastType == COMMENT && !strings.HasPrefix(lastValue, "/*") && !strings.HasSuffix(lastValue, "\n")
}

// MaterializedViewQuery returns the query of a CREATE MATERIALIZED VIEW statement, without WITH [NO] DATA
func MaterializedViewQuery(sql string, mode ParserMode) string {
	tkn := NewTokenizer(sql, mode)
	tkn.hashOperators = mode == ParserModePostgres
	for typ := 0; typ != AS; {
		if typ, _ = tkn.scanSkippingComments(); typ == 0 {
			panic(fmt.Sprintf("not a CREATE MATERIALIZED VIEW statement: %s", sql))
		}
	}
	start := tkn.offset()
	end := start
	for {
		typ, _ := tkn.scanSkippingComments()
		if typ == 0 || typ == ';' || typ == WITH_DATA_OPTION {
			return strings.TrimSpace(sql[start:end])
		}
		end = tkn.offset()
	}
}

// WithNoData returns a CREATE MATERIALIZED VIEW statement that does not fill the view
func WithNoData(sql string, mode ParserMode) string {
	query := MaterializedViewQuery(sql, mode)
	return sql[:strings.LastIndex(sql, query)] + query + " WITH NO DATA"
}

// NameAt returns the name at the offset, which may follow a qualifier there, or the contents of the
// string literal, with the index of its token
func NameAt(sql string, mode ParserMode, offset int) (name string, literal bool, index int) {
	tokens := scanTokens(sql, mode)
	index = slices.IndexFunc(tokens, func(token sqlToken) bool { return token.end > offset })
	if index < 0 {
		return "", false, index
	}
	for index+2 < len(tokens) && tokens[index+1].typ == '.' {
		index += 2
	}
	return tokens[index].val, tokens[index].typ == STRING, index
}

// ReplaceToken replaces the token with the index, which NameAt returns
func ReplaceToken(sql string, mode ParserMode, index int, replacement string) string {
	token := scanTokens(sql, mode)[index]
	return sql[:token.start] + replacement + sql[token.end:]
}

// CalledNames returns the names in the SQL that a parenthesis follows, and all words in its literals
func CalledNames(sql string, mode ParserMode) []string {
	var names []string
	tokens := scanTokens(sql, mode)
	for i, token := range tokens {
		if token.typ == STRING {
			names = append(names, Words(token.val, mode)...)
		} else if token.isWord() && i+1 < len(tokens) && tokens[i+1].typ == '(' {
			names = append(names, token.val)
		}
	}
	return names
}

// ReplaceQualifiers replaces the schema in front of the names, other than those of functions that are
// called, for which the function returns true. A literal may have such a name for a regclass.
func ReplaceQualifiers(sql string, mode ParserMode, schema string, matches func(schema, name string) bool) string {
	var replaced strings.Builder
	written := 0
	tokens := scanTokens(sql, mode)
	for i, token := range tokens {
		if token.typ == STRING {
			if literal := ReplaceQualifiers(token.val, mode, schema, matches); literal != token.val {
				replaced.WriteString(sql[written:token.start] + "'" + strings.ReplaceAll(literal, "'", "''") + "'")
				written = token.end
			}
		}
		if i+2 >= len(tokens) {
			continue
		}
		isCall := i+3 < len(tokens) && tokens[i+3].typ == '('
		if (i == 0 || tokens[i-1].typ != '.') && tokens[i+1].typ == '.' && !isCall && matches(tokens[i].val, tokens[i+2].val) {
			replaced.WriteString(sql[written:tokens[i].start] + schema)
			written = tokens[i].end
		}
	}
	return replaced.String() + sql[written:]
}

// IsUsedAsAlias reports whether the name is in the SQL other than as a qualifier, so that as a qualifier, it
// may be that of a column
func IsUsedAsAlias(sql string, mode ParserMode, name string) bool {
	tokens := scanTokens(sql, mode)
	for i, token := range tokens {
		if token.isWord() && token.val == name && (i+1 == len(tokens) || tokens[i+1].typ != '.') {
			return true
		}
	}
	return false
}

// StorageOptions returns the names that a CREATE INDEX or CREATE VIEW statement has in its WITH (...), with
// "tablespace" if an index has one
func StorageOptions(sql string, mode ParserMode) []string {
	var options []string
	tokens := slices.DeleteFunc(scanTokens(sql, mode), func(token sqlToken) bool { return token.typ == COMMENT })
	depth, hasColumns, inOptions := 0, false, false
	for i, token := range tokens {
		switch {
		case token.typ == '(':
			depth++
			inOptions = inOptions || depth == 1 && i > 0 && tokens[i-1].typ == WITH
		case token.typ == ')':
			depth--
			hasColumns = true
			inOptions = inOptions && depth > 0
		case depth == 0 && (token.typ == AS || token.typ == WHERE):
			return options
		case depth == 0 && hasColumns && token.val == "tablespace" && !token.quoted:
			options = append(options, token.val)
		case inOptions && depth == 1 && token.isWord() && (tokens[i-1].typ == '(' || tokens[i-1].typ == ','):
			name := token.val
			if i+2 < len(tokens) && tokens[i+1].typ == '.' {
				name += "." + tokens[i+2].val
			}
			options = append(options, name)
		}
	}
	return options
}

// WithIndexOption returns a CREATE INDEX statement that also has the assignment in its WITH (...)
func WithIndexOption(sql, assignment string, mode ParserMode) string {
	depth, hasColumns, end := 0, false, 0
	tokens := slices.DeleteFunc(scanTokens(sql, mode), func(token sqlToken) bool { return token.typ == COMMENT })
	for i, token := range tokens {
		switch {
		case token.typ == '(':
			depth++
		case token.typ == ')':
			depth--
			hasColumns = true
		case depth > 0 || !hasColumns:
		case token.typ == WITH && i+1 < len(tokens) && tokens[i+1].typ == '(':
			open := tokens[i+1].end
			return sql[:open] + assignment + ", " + sql[open:]
		case token.typ == WHERE || token.typ == ';' || token.val == "tablespace" && !token.quoted:
			return sql[:end] + " WITH (" + assignment + ")" + sql[end:]
		}
		end = token.end
	}
	return sql[:end] + " WITH (" + assignment + ")" + sql[end:]
}

// SplitLiterals returns the SQL with its string literals emptied, and what they contain
func SplitLiterals(sql string, mode ParserMode) (rest string, literals []string) {
	var emptied strings.Builder
	written := 0
	for _, token := range scanTokens(sql, mode) {
		if token.typ == STRING {
			emptied.WriteString(sql[written:token.start] + "''")
			written = token.end
			literals = append(literals, token.val)
		}
	}
	return emptied.String() + sql[written:], literals
}

// SetParameters returns the parameter that each statement sets, or an empty one for other statements than SET
func SetParameters(sql string, mode ParserMode) []string {
	var parameters []string
	var words []string
	for _, token := range append(scanTokens(sql, mode), sqlToken{typ: ';'}) {
		switch {
		case token.typ == COMMENT:
		case token.typ != ';':
			words = append(words, token.val)
		case len(words) > 0:
			parameter := ""
			if len(words) > 2 && words[0] == "set" {
				parameter = words[1]
				if parameter == "local" || parameter == "session" {
					parameter = words[2]
				}
			}
			parameters = append(parameters, parameter)
			words = nil
		}
	}
	return parameters
}

// EndsTransaction reports whether any of the statements is one that ends a transaction
func EndsTransaction(sql string, mode ParserMode) bool {
	tokens := slices.DeleteFunc(scanTokens(sql, mode), func(token sqlToken) bool { return token.typ == COMMENT })
	atStart, atomic := true, false
	for i, token := range tokens {
		next := func(offset int) string {
			if i+offset < len(tokens) {
				return tokens[i+offset].val
			}
			return ""
		}
		if token.val == "begin" && next(1) == "atomic" {
			atomic = true
		}
		if atStart {
			switch token.val {
			case "end":
				if !atomic {
					return true
				}
				atomic = false // The end of the body of a function
			case "commit", "abort":
				return true
			case "rollback":
				if next(1) != "to" && next(2) != "to" { // A savepoint
					return true
				}
			case "prepare":
				if next(1) == "transaction" {
					return true
				}
			}
		}
		atStart = token.typ == ';'
	}
	return false
}

// WithIndexName returns a CREATE INDEX that has no name with the given one, as SQL writes it
func WithIndexName(sql, name string, mode ParserMode) string {
	for _, token := range scanTokens(sql, mode) {
		if token.typ == ON {
			return sql[:token.start] + name + " " + sql[token.start:]
		}
	}
	return sql
}

// WithoutConcurrently returns a CREATE INDEX statement that runs in a transaction
func WithoutConcurrently(sql string, mode ParserMode) string {
	for _, token := range scanTokens(sql, mode) {
		if token.typ == ON {
			break
		}
		if token.val == "concurrently" && !token.quoted {
			return sql[:token.start] + strings.TrimLeft(sql[token.end:], " \n\r\t")
		}
	}
	return sql
}

// Words returns the identifiers and the keywords of the SQL, also those in its literals such as the body
// of a function
func Words(sql string, mode ParserMode) []string {
	var words []string
	for _, token := range scanTokens(sql, mode) {
		if token.isWord() {
			words = append(words, token.val)
		} else if token.typ == STRING {
			words = append(words, Words(token.val, mode)...)
		}
	}
	return words
}

func (t sqlToken) isWord() bool {
	first, _ := utf8.DecodeRuneInString(t.val)
	return t.quoted || t.typ != STRING && t.typ != COMMENT && (first == '_' || unicode.IsLetter(first))
}

var currentTimeWords = regexp.MustCompile(`(?i)\b(now|today|tomorrow|yesterday)\b`)

// NamesCurrentTime reports whether a literal is one that a date or time type takes for the current time
func NamesCurrentTime(literal string) bool {
	return currentTimeWords.MatchString(literal)
}

// ReplaceCurrentTime replaces the current time in the literals of a query with a date and a time
func ReplaceCurrentTime(sql string, mode ParserMode, date, time string) string {
	var replaced strings.Builder
	written := 0
	for _, token := range scanTokens(sql, mode) {
		if token.typ == STRING {
			replaced.WriteString(sql[written:token.start])
			replaced.WriteString(currentTimeWords.ReplaceAllStringFunc(sql[token.start:token.end], func(word string) string {
				if strings.EqualFold(word, "now") {
					return date + " " + time
				}
				return date
			}))
			written = token.end
		}
	}
	return replaced.String() + sql[written:]
}

// DifferInQuotes reports whether an identifier of one statement is in the other with other quotes, so
// that PostgreSQL, which folds an unquoted identifier to lower case, takes it for another name
func DifferInQuotes(a, b string, mode ParserMode) bool {
	identifiers := func(sql string) (names, folded map[string]bool) {
		names, folded = map[string]bool{}, map[string]bool{}
		tokens := slices.DeleteFunc(scanTokens(sql, mode), func(token sqlToken) bool { return token.typ == COMMENT })
		prev := 0
		for i, token := range tokens {
			typ, val, quoted := token.typ, token.val, token.quoted
			// A function or a type, such as count and date, may have the name of a column
			kind := "column "
			if i+1 < len(tokens) && tokens[i+1].typ == '(' {
				kind = "function "
			}
			if prev == TYPECAST {
				kind = "type "
			}
			prev = typ
			lowered := strings.ToLower(val)
			if typ == STRING || !quoted && IsPostgresReservedKeyword(lowered) {
				continue
			}
			if !quoted {
				val = lowered
			}
			names[kind+val] = true
			folded[kind+lowered] = true
		}
		return names, folded
	}
	namesA, foldedA := identifiers(a)
	namesB, foldedB := identifiers(b)
	missing := func(names, otherNames, otherFolded map[string]bool) bool {
		for name := range names {
			if lowered := strings.ToLower(name); name != lowered && !otherNames[name] && otherFolded[lowered] {
				return true
			}
		}
		return false
	}
	return missing(namesA, namesB, foldedB) || missing(namesB, namesA, foldedA)
}

// ReplaceViewName returns a CREATE VIEW statement with its view named by name
func ReplaceViewName(sql string, mode ParserMode, name string) string {
	tkn := NewTokenizer(sql, mode)
	for {
		typ, _ := tkn.scanSkippingComments()
		if typ == VIEW {
			break
		}
		if typ == 0 {
			panic(fmt.Sprintf("not a CREATE VIEW statement: %s", sql))
		}
	}
	start := tkn.offset()
	end := start
	prev := 0
	for {
		typ, val := tkn.scanSkippingComments()
		// A materialized view names its tablespace after its name, unless the name goes on after a dot
		if typ == ID && end > start && prev != '.' && strings.EqualFold(val, "tablespace") {
			typ = 0
		}
		if end == start && (typ == IF || typ == NOT || typ == EXISTS) {
			start = tkn.offset()
			end = start
			continue
		}
		switch typ {
		case '(', AS, WITH, USING, 0:
			return sql[:start] + " " + name + sql[end:]
		}
		end = tkn.offset()
		prev = typ
	}
}
