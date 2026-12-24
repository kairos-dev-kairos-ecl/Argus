package storage

import (
	"errors"
	"regexp"
	"strings"
)

// The functions that a user's query may call. The grants of argus_query do not
// cover functions: hasColumnInTable() connects to any host and file() reads the
// server's files without one, and values() and others run SQL that is hidden in
// a string argument.
//
// So before adding a name, make sure that the function reaches no file, network,
// dictionary, server setting or other user's data, does not wait, and does not
// take SQL, a table structure or a function name as a string. Leave out what takes
// quadratic time, such as editDistance(): ClickHouse checks its time limit only
// between blocks of rows, and one row can keep such a function busy for minutes.
// Leave out what makes a long string from nothing, such as repeat(): an error that
// quotes a string costs ClickHouse about 9 times its size.
// If it takes a type as a string, add it to typedFunctions too. The names here
// also apply to table functions, which is why format() is missing.
//
// Case is ignored. TestQueryFunctions_MatchTheServer compares the lists with
// what the server has.
var queryFunctions = nameSet(
	// Table functions
	`numbers zeros generateSeries generate_series`,

	// Window functions; aggregates work as such too
	`row_number rank dense_rank denseRank percent_rank percentRank ntile nth_value
	lagInFrame leadInFrame nonNegativeDerivative`,

	// Conditions, and what ClickHouse turns operators and CASE into
	`and or not xor equals notEquals less lessOrEquals greater greaterOrEquals
	if multiIf caseWithExpression exists grouping in notIn
	isNull isNotNull ifNull nullIf coalesce assumeNotNull toNullable
	isNaN isFinite isInfinite ifNotFinite isZeroOrNull
	greatest least clamp transform ignore materialize`,

	// Math
	`plus minus multiply divide intDiv intDivOrZero modulo moduloOrZero positiveModulo
	mod negate abs sign gcd lcm round roundBankers floor ceil ceiling trunc truncate
	roundToExp2 roundDuration roundDown sqrt cbrt exp exp2 exp10 ln log log2 log10 log1p
	pow power sin cos tan asin acos atan atan2 sinh cosh tanh hypot sigmoid erf erfc
	pi e degrees radians widthBucket width_bucket
	bitAnd bitOr bitXor bitNot bitShiftLeft bitShiftRight bitTest bitTestAll bitTestAny
	bitCount bitHammingDistance rand rand32 rand64`,

	// Strings
	`length lengthUTF8 char_length character_length octet_length empty notEmpty
	lower upper lcase ucase lowerUTF8 upperUTF8 initcap reverse reverseUTF8
	concat concat_ws concatWithSeparator substring substr mid substringUTF8
	substringIndex left right leftUTF8 rightUTF8
	trim ltrim rtrim trimLeft trimRight trimBoth appendTrailingCharIfAbsent
	startsWith endsWith position positionUTF8 positionCaseInsensitive
	positionCaseInsensitiveUTF8 locate instr
	multiSearchAny multiSearchAnyCaseInsensitive multiSearchAnyUTF8
	multiSearchAnyCaseInsensitiveUTF8 multiSearchFirstIndex multiSearchFirstPosition
	multiSearchAllPositions countSubstrings countSubstringsCaseInsensitive
	hasToken hasTokenCaseInsensitive hasTokenOrNull hasSubsequence
	like notLike ilike notILike replace replaceOne replaceAll translate translateUTF8
	splitByChar splitByString splitByRegexp splitByWhitespace splitByNonAlpha splitByAlpha
	alphaTokens tokens ngrams ascii char isValidUTF8 toValidUTF8
	normalizeUTF8NFC normalizeUTF8NFKC stringJaccardIndex ngramDistance ngramDistanceCaseInsensitive ngramSearch
	ngramSearchCaseInsensitive bar
	formatReadableSize formatReadableDecimalSize formatReadableQuantity
	formatReadableTimeDelta`,

	// Regular expressions
	`match extract extractAll extractGroups extractAllGroups extractAllGroupsHorizontal
	extractAllGroupsVertical regexpExtract regexp_extract regexpQuoteMeta
	replaceRegexpOne replaceRegexpAll regexp_replace countMatches countMatchesCaseInsensitive`,

	// Encodings
	`hex unhex bin unbin base64Encode base64Decode tryBase64Decode base64URLEncode
	base64URLDecode tryBase64URLDecode to_base64 from_base64 base58Encode base58Decode
	tryBase58Decode encodeURLComponent decodeURLComponent encodeURLFormComponent
	decodeURLFormComponent decodeXMLComponent decodeHTMLComponent extractTextFromHTML`,

	// URLs and IP addresses
	`protocol domain domainWithoutWWW topLevelDomain firstSignificantSubdomain
	cutToFirstSignificantSubdomain port path pathFull queryString fragment
	queryStringAndFragment extractURLParameter extractURLParameters
	extractURLParameterNames cutWWW cutQueryString cutFragment cutURLParameter
	IPv4NumToString IPv4StringToNum IPv4StringToNumOrNull IPv6NumToString IPv6StringToNum
	IPv6StringToNumOrNull IPv4NumToStringClassC IPv4ToIPv6 IPv4CIDRToRange IPv6CIDRToRange
	toIPv4 toIPv4OrNull toIPv4OrDefault toIPv6 toIPv6OrNull toIPv6OrDefault
	isIPv4String isIPv6String isIPAddressInRange`,

	// Dates and times
	`now now64 today yesterday curdate current_date current_timestamp
	date toDate toDateOrNull toDateOrZero toDate32 toDate32OrNull toDateTime toDateTime32
	toDateTimeOrNull toDateTimeOrZero toDateTime64 toDateTime64OrNull toDateTime64OrZero
	timestamp makeDate makeDateTime makeDateTime64 parseDateTime parseDateTimeOrNull
	parseDateTimeBestEffort parseDateTimeBestEffortOrNull parseDateTimeBestEffortOrZero
	parseDateTime64BestEffort parseDateTime64BestEffortOrNull
	toYear toQuarter toMonth toWeek toISOWeek toISOYear toYearWeek toDayOfYear toDayOfMonth
	toDayOfWeek toHour toMinute toSecond toMillisecond toTime year quarter month week day
	dayOfYear dayOfMonth dayOfWeek hour minute second millisecond dateName monthName
	toYYYYMM toYYYYMMDD toYYYYMMDDhhmmss toMonday
	toStartOfYear toStartOfQuarter toStartOfMonth toStartOfWeek toStartOfDay toStartOfHour
	toStartOfMinute toStartOfSecond toStartOfMillisecond toStartOfFiveMinutes
	toStartOfFiveMinute toStartOfTenMinutes toStartOfFifteenMinutes toStartOfInterval
	toLastDayOfMonth toLastDayOfWeek last_day dateTrunc date_trunc timeSlot timeSlots
	toUnixTimestamp toUnixTimestamp64Milli toUnixTimestamp64Micro toUnixTimestamp64Nano
	fromUnixTimestamp from_unixtime fromUnixTimestamp64Milli fromUnixTimestamp64Micro
	fromUnixTimestamp64Nano to_unixtime formatDateTime date_format
	toRelativeDayNum toRelativeHourNum toRelativeMinuteNum toRelativeSecondNum
	dateDiff date_diff timestampDiff timestamp_diff age timeDiff
	addYears addQuarters addMonths addWeeks addDays addHours addMinutes addSeconds
	addMilliseconds subtractYears subtractQuarters subtractMonths subtractWeeks
	subtractDays subtractHours subtractMinutes subtractSeconds subtractMilliseconds
	addDate subDate addInterval subtractInterval toTimeZone timeZoneOf timeZoneOffset
	toUTCTimestamp fromUTCTimestamp
	toIntervalNanosecond toIntervalMicrosecond toIntervalMillisecond toIntervalSecond
	toIntervalMinute toIntervalHour toIntervalDay toIntervalWeek toIntervalMonth
	toIntervalQuarter toIntervalYear tumble tumbleStart tumbleEnd hop hopStart hopEnd`,

	// Conversion
	`cast accurateCast accurateCastOrNull accurateCastOrDefault
	toString toFixedString toStringCutToZero toBool toTypeName toLowCardinality
	toInt8 toInt16 toInt32 toInt64 toInt128 toInt256
	toInt8OrNull toInt16OrNull toInt32OrNull toInt64OrNull
	toInt8OrZero toInt16OrZero toInt32OrZero toInt64OrZero
	toUInt8 toUInt16 toUInt32 toUInt64 toUInt128 toUInt256
	toUInt8OrNull toUInt16OrNull toUInt32OrNull toUInt64OrNull
	toUInt8OrZero toUInt16OrZero toUInt32OrZero toUInt64OrZero
	toFloat32 toFloat64 toFloat32OrNull toFloat64OrNull toFloat32OrZero toFloat64OrZero
	toDecimal32 toDecimal64 toDecimal128 toDecimal32OrNull toDecimal64OrNull
	toDecimalString toUUID toUUIDOrNull toUUIDOrZero parseReadableSize parseTimeDelta`,

	// Arrays
	`array range arrayJoin arrayElement has hasAll hasAny indexOf countEqual
	arrayMap arrayFilter arrayExists arrayAll arrayCount arrayFirst arrayFirstOrNull
	arrayFirstIndex arrayLast arrayLastOrNull arrayLastIndex arrayFold
	arraySum arrayAvg arrayMin arrayMax arrayProduct arrayUniq arrayDistinct arrayCompact
	arrayConcat arrayFlatten flatten arraySort arrayReverseSort arrayPartialSort
	arrayReverse arraySlice arrayResize arrayPushBack arrayPushFront arrayPopBack
	arrayPopFront arrayStringConcat arrayZip arrayEnumerate arrayEnumerateUniq
	arrayEnumerateDense arrayDifference arrayCumSum arrayCumSumNonNegative arrayIntersect
	arrayJaccardIndex arraySplit arrayReverseSplit arrayFill arrayReverseFill
	arrayWithConstant arrayRotateLeft arrayRotateRight arrayShiftLeft arrayShiftRight
	arrayShingles arrayDotProduct emptyArrayString emptyArrayUInt64 emptyArrayFloat64`,

	// Maps and tuples
	`map mapFromArrays mapKeys mapValues mapContains mapContainsKeyLike mapExtractKeyLike
	mapFilter mapApply mapExists mapAll mapSort mapReverseSort mapUpdate mapConcat mapAdd
	mapSubtract tuple tupleElement untuple tupleConcat tupleNames tupleToNameValuePairs
	L1Distance L2Distance cosineDistance L1Norm L2Norm`,

	// JSON
	`isValidJSON JSONHas JSONLength JSONArrayLength JSON_ARRAY_LENGTH JSONType JSONKey
	JSONExtract JSONExtractString JSONExtractInt JSONExtractUInt JSONExtractFloat
	JSONExtractBool JSONExtractRaw JSONExtractArrayRaw JSONExtractKeys
	JSONExtractKeysAndValues JSONExtractKeysAndValuesRaw JSON_VALUE JSON_QUERY JSON_EXISTS
	simpleJSONHas simpleJSONExtractString simpleJSONExtractInt simpleJSONExtractUInt
	simpleJSONExtractFloat simpleJSONExtractBool simpleJSONExtractRaw
	visitParamHas visitParamExtractString visitParamExtractInt visitParamExtractUInt
	visitParamExtractFloat visitParamExtractBool visitParamExtractRaw
	toJSONString extractKeyValuePairs`,

	// Hashes
	`MD5 SHA1 SHA224 SHA256 SHA384 SHA512 halfMD5 sipHash64 sipHash128 cityHash64
	farmHash64 metroHash64 murmurHash2_64 murmurHash3_32 murmurHash3_64 murmurHash3_128
	xxHash32 xxHash64 xxh3 CRC32 CRC64 intHash32 intHash64`,
)

// queryAggregates also work with the suffixes in aggregateSuffix.
var queryAggregates = nameSet(
	`count sum avg min max any anyLast any_value anyHeavy first_value last_value
	argMin argMax avgWeighted sumKahan sumWithOverflow sumCount singleValueOrNull
	uniq uniqExact uniqCombined uniqCombined64 uniqHLL12 uniqTheta uniqUpTo
	median quantile quantiles medianExact quantileExact quantilesExact quantileExactLow
	quantileExactHigh quantileExactInclusive quantilesExactInclusive
	quantileExactExclusive quantilesExactExclusive quantileExactWeighted
	medianTDigest quantileTDigest quantilesTDigest quantileTiming quantilesTiming
	quantileBFloat16 quantileDeterministic quantileInterpolatedWeighted quantileDD
	stddevPop stddevSamp varPop varSamp stddevPopStable stddevSampStable varPopStable
	varSampStable std stddev_pop stddev_samp var_pop var_samp covarPop covarSamp covar_pop
	covar_samp corr corrStable skewPop skewSamp kurtPop kurtSamp entropy
	simpleLinearRegression studentTTest welchTTest mannWhitneyUTest kolmogorovSmirnovTest
	meanZTest rankCorr cramersV theilsU contingency
	groupArray array_agg groupUniqArray groupArraySample groupArrayLast groupArraySorted
	groupArrayInsertAt groupArrayMovingSum groupArrayMovingAvg groupArrayIntersect
	groupConcat group_concat groupBitAnd groupBitOr groupBitXor bit_and bit_or bit_xor
	topK topKWeighted approx_top_k approx_top_count approx_top_sum
	histogram sparkbar boundingRatio deltaSum deltaSumTimestamp maxIntersections
	maxIntersectionsPosition intervalLengthSum largestTriangleThreeBuckets lttb
	exponentialMovingAverage exponentialTimeDecayedAvg exponentialTimeDecayedSum
	windowFunnel retention sequenceMatch sequenceCount`,
)

// aggregateSuffix leaves out -State and -Merge, which handle a function's
// internal state as raw bytes.
var aggregateSuffix = regexp.MustCompile(`(If|Array|Map|Distinct|OrNull|OrDefault|ForEach|ArgMin|ArgMax)$`)

// queryKeywords may be followed by a parenthesis in SQL that ClickHouse has
// formatted, where they are always in upper case.
var queryKeywords = nameSet(
	`SELECT DISTINCT WITH AS FROM JOIN ON USING PREWHERE WHERE BY SETS HAVING QUALIFY
	LIMIT TO STEP INTERPOLATE UNION ALL EXCEPT INTERSECT OVER COLUMNS REPLACE STRICT APPLY
	AND OR NOT IN LIKE ILIKE`,
)

// typedFunctions take a type as a string, in the argument with this index; -1 is
// the last one.
var typedFunctions = map[string]int{
	"cast": 1, "accuratecast": 1, "accuratecastornull": 1, "accuratecastordefault": 1,
	"jsonextract": -1, "jsonextractkeysandvalues": -1,
}

func nameSet(lists ...string) map[string]bool {
	set := map[string]bool{}
	for _, list := range lists {
		for _, name := range strings.Fields(list) {
			set[strings.ToLower(name)] = true
		}
	}
	return set
}

func functionAllowed(name string) bool {
	if queryFunctions[strings.ToLower(name)] {
		return true
	}
	for !queryAggregates[strings.ToLower(name)] {
		suffix := aggregateSuffix.FindString(name)
		if suffix == "" {
			return false
		}
		name = strings.TrimSuffix(name, suffix)
	}
	return true
}

// FunctionNotAllowedError names a function that is not on the list. Its text is
// safe to send back.
type FunctionNotAllowedError struct{ Name string }

func (e *FunctionNotAllowedError) Error() string {
	return "function not allowed: " + e.Name
}

// checkFormattedQuery decides whether sql may run. It must be the output of
// formatQuery, and the very text that is then sent: formatting leaves only a
// small part of ClickHouse's syntax, and anything outside it is an error here.
// In that part every call of a function is a name before a parenthesis, except
// in the column transformer APPLY.
func checkFormattedQuery(sql string) error {
	tokens, err := tokenize(sql)
	if err != nil {
		return err
	}
	at := func(i int) token {
		if i < 0 || i >= len(tokens) {
			return token{}
		}
		return tokens[i]
	}

	first := 0
	for at(first).isSymbol("(") {
		first++
	}
	if t := at(first); !t.isWord("SELECT") && !t.isWord("WITH") {
		return ErrQueryNotSelect
	}

	for i, t := range tokens {
		if t.isWord("SETTINGS") {
			return ErrQuerySettings
		}
		// With AS it is a common table expression of that name
		if t.isWord("WITH") && at(i+1).isWord("TOTALS") && !at(i+2).isWord("AS") {
			return ErrQueryTotals
		}
		if t.kind == tokenWord && strings.EqualFold(t.text, "APPLY") {
			next := i + 1
			for at(next).isSymbol("(") {
				next++
			}
			// A lambda's own calls are found like all others
			if f := at(next); f.isName() && !at(next+1).isSymbol("->") && !functionAllowed(f.text) {
				return notAllowed(f)
			}
		}
		if !t.isName() || !at(i+1).isSymbol("(") {
			continue
		}
		keyword := t.kind == tokenWord && t.text == strings.ToUpper(t.text) && queryKeywords[strings.ToLower(t.text)]
		// After a dot it is a parametrised view, or COLUMNS
		if !keyword && (at(i-1).isSymbol(".") || !functionAllowed(t.text)) {
			return notAllowed(t)
		}
		if index, typed := typedFunctions[strings.ToLower(t.text)]; typed && !typeAllowed(tokens[i+2:], index) {
			return ErrQueryType
		}
	}
	return nil
}

// typeAllowed checks the type among a function's arguments, which tokens starts
// with. An AggregateFunction would read raw bytes as a function's internal state.
// Only a literal can be checked, and ClickHouse also accepts an expression.
func typeAllowed(tokens []token, index int) bool {
	var args [][]token
	depth, start := 0, 0
	for i, t := range tokens {
		end := false
		switch {
		case t.isSymbol("("), t.isSymbol("["):
			depth++
		case t.isSymbol(")"), t.isSymbol("]"):
			depth--
			end = depth < 0
		case t.isSymbol(","):
			end = depth == 0
		}
		if end {
			args = append(args, tokens[start:i])
			start = i + 1
		}
		if depth < 0 {
			break
		}
	}
	if index < 0 {
		index += len(args)
	}
	if index < 1 || index >= len(args) || len(args[index]) != 1 || args[index][0].kind != tokenString {
		return false
	}
	// A type can have quoted names in it, with escapes of their own
	name := strings.ReplaceAll(args[index][0].literal, `\'`, `'`)
	return !strings.Contains(name, `\`) && !strings.Contains(strings.ToLower(name), "aggregatefunction")
}

func notAllowed(t token) error {
	return &FunctionNotAllowedError{Name: t.text[:min(len(t.text), 64)]}
}

type tokenKind int

const (
	tokenOther  tokenKind = iota + 1 // a number or punctuation
	tokenWord                        // a keyword or a bare identifier
	tokenQuoted                      // a quoted identifier; its text keeps any escapes, which no list has
	tokenString                      // a string literal, its content as written in literal
)

// token must be compared with isWord and isSymbol, not by its text alone: a quoted
// identifier can have any text, such as a parenthesis.
type token struct {
	kind    tokenKind
	text    string
	literal string // apart from text, so that no content passes for syntax
}

func (t token) isName() bool                { return t.kind == tokenWord || t.kind == tokenQuoted }
func (t token) isWord(word string) bool     { return t.kind == tokenWord && t.text == word }
func (t token) isSymbol(symbol string) bool { return t.kind == tokenOther && t.text == symbol }

var (
	errUnreadable = errors.New("formatted query has unexpected syntax")

	wordPattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)
	numberPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]*)?([eE][+-]?[0-9]+)?`)
	symbolPattern = regexp.MustCompile(`^(->|!=|[()\[\],.+\-*/%=<>])`)
)

// tokenize splits formatted SQL. It fails on whatever it does not know, such as
// comments, heredocs, query parameters and characters beyond ASCII outside
// quotes. ClickHouse must not see other tokens than this does.
func tokenize(sql string) ([]token, error) {
	var tokens []token
	for {
		sql = strings.TrimLeft(sql, " \n")
		if sql == "" {
			return tokens, nil
		}
		t := token{kind: tokenOther}
		size := 0
		switch c := sql[0]; {
		case strings.HasPrefix(sql, "--"), strings.HasPrefix(sql, "/*"):
			return nil, errUnreadable
		case c == '\'' || c == '`' || c == '"':
			if size = quotedSize(sql); size == 0 {
				return nil, errUnreadable
			}
			if content := sql[1 : size-1]; c == '\'' {
				t.kind, t.literal = tokenString, content
			} else {
				t.kind, t.text = tokenQuoted, content
			}
		case c >= '0' && c <= '9':
			size = len(numberPattern.FindString(sql))
		default:
			if size = len(wordPattern.FindString(sql)); size > 0 {
				t.kind, t.text = tokenWord, sql[:size]
			} else if size = len(symbolPattern.FindString(sql)); size > 0 {
				t.text = sql[:size]
			} else {
				return nil, errUnreadable
			}
		}
		// What follows a name, number or quote directly can change its meaning:
		// 1file is a name, and in x'5c' a backslash escapes nothing
		if sql = sql[size:]; sql != "" && (t.kind != tokenOther || t.text == "") && !strings.ContainsAny(sql[:1], " \n()[],.") {
			return nil, errUnreadable
		}
		tokens = append(tokens, t)
	}
}

// quotedSize returns the length of the quoted text that sql starts with, or 0 if
// it does not end.
func quotedSize(sql string) int {
	for i := 1; i < len(sql); i++ {
		switch sql[i] {
		case '\\':
			i++
		case sql[0]:
			return i + 1
		}
	}
	return 0
}
