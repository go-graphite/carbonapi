package promapi

import (
	"errors"
	"maps"
	"slices"

	"github.com/prometheus/prometheus/util/annotations"
)

func responseAnnotations(a annotations.Annotations, expression string, frontend, truncated bool) ([]string, []string) {
	if frontend {
		// The frontend protocol predates the engine's sort-in-range warning.
		filtered := make(annotations.Annotations, len(a))
		for key, annotation := range a {
			if !errors.Is(annotation, annotations.SortInRangeQueryWarning) {
				filtered[key] = annotation
			}
		}
		a = filtered
	}
	if truncated {
		if !frontend {
			a = maps.Clone(a)
		}
		a.Add(errors.New(truncationWarning))
	}
	warnings, infos := a.AsStrings(expression, 10, 10)
	// Keep any omission notice at the end of its annotation list.
	slices.Sort(warnings[:min(len(warnings), 10)])
	slices.Sort(infos[:min(len(infos), 10)])
	return warnings, infos
}
