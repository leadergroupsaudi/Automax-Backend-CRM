package repository

// The report builder and the query speak different dialects. The builder's
// operator names are the ones a person reads in the filter row ("Greater
// than", "Before"); the query's are the ones SQL suggests. Nine of the
// builder's twenty had no case in either query path, so picking them produced
// a filter that was logged and dropped - the report came back with the rows
// the person had just asked to exclude, and nothing on the screen said so.
//
// The translation lives at the boundary, in one place, so that reports ALREADY
// SAVED with these operators start working rather than needing to be rebuilt.

// reportOperatorAliases are the builder's names for operators the query
// already implements under another name.
var reportOperatorAliases = map[string]string{
	"is_empty":              "is_null",
	"is_not_empty":          "is_not_null",
	"greater_than":          "gt",
	"less_than":             "lt",
	"greater_than_or_equal": "gte",
	"less_than_or_equal":    "lte",
	// A date "after X" is "> X" and "before X" is "< X". The builder names
	// them for the reading, the query for the comparison.
	"after":  "gt",
	"before": "lt",
}

// ReportOperator is the builder's operator as the query understands it.
//
// "on_date" is deliberately NOT an alias: a day is a range, and comparing a
// timestamp to a date by equality matches only the single instant at
// midnight. Both query paths expand it into a range over the day instead.
func ReportOperator(op string) string {
	if mapped, ok := reportOperatorAliases[op]; ok {
		return mapped
	}
	return op
}
