package guardrails

import "strings"

// explain_query accepts a function call only when all of these hold:
//
//   - it is not schema-qualified: MariaDB resolves db.name(...) to the stored routine db.name even
//     when name is a built-in;
//   - its name is in the allowlist for that parser node type;
//   - it is written strictly as name(...): MariaDB resolves a backtick-quoted name, and (for functions
//     defined in its grammar rather than its function registry) a name separated from the parenthesis by
//     whitespace or a comment, to a stored routine of that name in the default database;
//   - geometry constructors have the argument count MariaDB's grammar expects, because any other count
//     makes the parser fall back to routine resolution.
//
// The lists were derived from MariaDB's source registries (sql/item_create.cc and sql/item_geofunc.cc)
// at tags mariadb-10.6.1, 10.6.11, 10.11.2, 11.4.0 and 11.8.0, then every name was exercised on real
// 10.6, 10.11, 11.4 and 11.8 servers. A name is included only if it is built-in on all four versions and
// present at the first stable release of each series, so nothing here depends on the patch level.
// Functions newer than that (crc32c, json_overlaps, format_bytes, vec_*, ...) are left out on purpose:
// on an older server they would resolve to a routine. Also excluded: every function with side effects
// (sleep, benchmark, get_lock, release_lock, is_free_lock, is_used_lock, release_all_locks, load_file,
// master_gtid_wait, master_pos_wait, nextval/setvalue/getval, binlog_gtid_pos, wsrep_*), last_insert_id
// (its one-argument form changes session state), and the obsolete password schemes (password,
// old_password, encode, decode, encrypt, des_encrypt, des_decrypt).
//
// char, character and insert are deliberately absent: the parser emits those literal names only for
// backtick-quoted calls, which MariaDB resolves to a routine. Bare calls become char_func and insert_func.

// functionSet builds a lookup table from a whitespace-separated list.
func functionSet(list string) map[string]struct{} {
	m := make(map[string]struct{}, strings.Count(list, " ")+1)
	for _, name := range strings.Fields(list) {
		m[name] = struct{}{}
	}
	return m
}

// scalarFunctions are the names accepted in an ast.FuncCallExpr: pure built-ins, plus the names the
// parser synthesises for DATE '...', TIME '...' and TIMESTAMP '...' literals (parserLiteralNames).
// In order: numeric, string, date and time, JSON, hashing and compression, dynamic columns, control
// and misc, session and server information, spatial, geometry constructors. date_add and date_sub
// are also what the parser emits for date +/- INTERVAL n unit; char_func and insert_func are its
// names for CHAR() and INSERT().
var scalarFunctions = functionSet(`
		abs acos asin atan atan2 bit_count bit_length ceil ceiling conv cos cot crc32 degrees exp
		floor greatest least ln log log10 log2 pi pow power radians rand round sign sin sqrt tan

		ascii bin char_length character_length chr concat concat_ws concat_operator_oracle convert
		elt export_set field find_in_set format hex from_base64 to_base64 char_func insert_func
		instr lcase lower left right length lengthb locate lpad lpad_oracle ltrim ltrim_oracle
		make_set mid oct octet_length ord position quote regexp_instr regexp_replace regexp_substr
		replace replace_oracle reverse rpad rpad_oracle rtrim rtrim_oracle soundex space strcmp
		substring substr substring_index substr_oracle trim unhex ucase upper weight_string

		add_months adddate addtime convert_tz curdate curtime current_date current_time
		current_timestamp date date_add date_sub datediff day dayname dayofmonth dayofweek
		dayofyear extract from_days from_unixtime get_format hour interval last_day localtime
		localtimestamp date_format makedate maketime microsecond minute month monthname now
		period_add period_diff quarter second sec_to_time str_to_date subdate subtime sysdate time
		timestamp timestampadd timestampdiff time_format time_to_sec timediff to_char to_days
		to_seconds unix_timestamp utc_date utc_time utc_timestamp week weekday weekofyear year
		yearweek

		json_array json_array_append json_array_insert json_compact json_contains
		json_contains_path json_depth json_detailed json_exists json_extract json_insert json_keys
		json_length json_loose json_merge json_merge_patch json_merge_preserve json_object
		json_pretty json_query json_quote json_remove json_replace json_search json_set json_type
		json_unquote json_valid json_value

		aes_decrypt aes_encrypt compress md5 sha sha1 sha2 uncompress uncompressed_length

		column_check column_exists column_json column_list

		coalesce decode_histogram decode_oracle extractvalue if ifnull isnull name_const nullif
		nvl nvl2 updatexml

		collation coercibility connection_id current_role current_user database found_rows
		row_count schema session_user sys_guid system_user user uuid uuid_short version

		area asbinary astext aswkb aswkt boundary buffer centroid contains convexhull crosses
		dimension disjoint endpoint envelope equals exteriorring geomcollfromtext geomcollfromwkb
		geometrycollectionfromtext geometrycollectionfromwkb geometryfromtext geometryfromwkb
		geometryn geometrytype geomfromtext geomfromwkb glength interiorringn intersects isclosed
		isempty isring issimple linefromtext linefromwkb linestringfromtext linestringfromwkb
		mbrcontains mbrdisjoint mbrequal mbrequals mbrintersects mbroverlaps mbrtouches mbrwithin
		mlinefromtext mlinefromwkb mpointfromtext mpointfromwkb mpolyfromtext mpolyfromwkb
		multilinestringfromtext multilinestringfromwkb multipointfromtext multipointfromwkb
		multipolygonfromtext multipolygonfromwkb numgeometries numinteriorrings numpoints overlaps
		pointfromtext pointfromwkb pointn pointonsurface polyfromtext polyfromwkb polygonfromtext
		polygonfromwkb srid st_area st_asbinary st_asgeojson st_astext st_aswkb st_aswkt
		st_boundary st_buffer st_centroid st_contains st_convexhull st_crosses st_difference
		st_dimension st_disjoint st_distance st_distance_sphere st_endpoint st_envelope st_equals
		st_exteriorring st_geomcollfromtext st_geomcollfromwkb st_geometrycollectionfromtext
		st_geometrycollectionfromwkb st_geometryfromtext st_geometryfromwkb st_geometryn
		st_geometrytype st_geomfromgeojson st_geomfromtext st_geomfromwkb st_interiorringn
		st_intersection st_intersects st_isclosed st_isempty st_isring st_issimple st_length
		st_linefromtext st_linefromwkb st_linestringfromtext st_linestringfromwkb st_mlinefromtext
		st_mlinefromwkb st_mpointfromtext st_mpointfromwkb st_mpolyfromtext st_mpolyfromwkb
		st_multilinestringfromtext st_multilinestringfromwkb st_multipointfromtext
		st_multipointfromwkb st_multipolygonfromtext st_multipolygonfromwkb st_numgeometries
		st_numinteriorrings st_numpoints st_overlaps st_pointfromtext st_pointfromwkb st_pointn
		st_pointonsurface st_polyfromtext st_polyfromwkb st_polygonfromtext st_polygonfromwkb
		st_relate st_srid st_startpoint st_symdifference st_touches st_union st_within st_x st_y
		startpoint touches within x y

		geometrycollection linestring multilinestring multipoint multipolygon point polygon
`)

// parserLiteralNames holds the parser-internal names for date/time literals. A backtick in each name
// keeps them out of the raw string above.
var parserLiteralNames = functionSet("'tidb`.(dateliteral 'tidb`.(timeliteral 'tidb`.(timestampliteral")

func init() {
	for name := range parserLiteralNames {
		scalarFunctions[name] = struct{}{}
	}
}

// aggregateFunctions are the names accepted in an ast.AggregateFuncExpr and as window functions.
var aggregateFunctions = functionSet(`
		avg bit_and bit_or bit_xor count group_concat json_arrayagg json_objectagg max min std
		stddev stddev_pop stddev_samp sum var_pop var_samp variance
`)

// windowFunctions are the names accepted in an ast.WindowFuncExpr besides the aggregates.
var windowFunctions = functionSet(`
		cume_dist dense_rank first_value lag last_value lead nth_value ntile percent_rank rank
		row_number
`)

// constructorArity is [min, max] argument count for each geometry constructor; -1 means unbounded.
var constructorArity = map[string][2]int{
	"point":              {2, 2},
	"geometrycollection": {1, -1},
	"linestring":         {1, -1},
	"multilinestring":    {1, -1},
	"multipoint":         {1, -1},
	"multipolygon":       {1, -1},
	"polygon":            {1, -1},
}
