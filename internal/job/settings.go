package job

import "strings"

// Unknown names optional settings that this cook acts as if it didn't know. It is there
// only because the tests of cook update need a version that knows fewer.
var Unknown []string

// Settings returns every setting that this cook knows, such as "job.toml: locked".
// cook update compares those of two versions.
func Settings() []string {
	var known []string
	sample := func(file string, values map[string]any) *table {
		return &table{file: file, values: values, problems: new([]string), absent: true, known: &known}
	}
	readRepo(sample("repo.toml", nil))
	readJob(sample("job.toml", map[string]any{"schedule": []map[string]any{{}}}))
	for i, setting := range known {
		known[i] = strings.Replace(setting, EntryPlace(0), " in [[schedule]]", 1)
	}
	return known
}
