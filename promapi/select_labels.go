package promapi

import (
	"errors"

	"github.com/go-graphite/carbonapi/promapi/internal/promwire"
	"github.com/prometheus/prometheus/model/labels"
)

type selectLabelDecoder struct {
	builder labels.ScratchBuilder
}

func (d *selectLabelDecoder) decode(in []promwire.Label) (labels.Labels, error) {
	d.builder.Reset()
	ordered := true
	for i, l := range in {
		if i != 0 && in[i-1].Name >= l.Name {
			ordered = false
		}
		d.builder.Add(l.Name, l.Value)
	}
	if !ordered {
		d.builder.Sort()
	}
	return checkedSelectLabels(d.builder.Labels())
}

func selectLabels(in []promwire.Label) (labels.Labels, error) {
	builder := labels.NewScratchBuilder(len(in))
	for _, l := range in {
		builder.Add(l.Name, l.Value)
	}
	builder.Sort()
	return checkedSelectLabels(builder.Labels())
}

func selectRowLabels(row promwire.Series, decode func([]promwire.Label) (labels.Labels, error)) (labels.Labels, error) {
	if !row.LabelSet.IsEmpty() {
		return checkedSelectLabels(row.LabelSet)
	}
	return decode(row.Labels)
}

func checkedSelectLabels(ls labels.Labels) (labels.Labels, error) {
	if _, duplicate := ls.HasDuplicateLabelNames(); duplicate {
		return labels.EmptyLabels(), errors.New("select backend returned duplicate label names")
	}
	return ls, nil
}
