package models

import "testing"

func TestBootEpochOf(t *testing.T) {
	cases := []struct {
		name string
		mock *Mock
		want int
	}{
		{name: "nil_mock", mock: nil, want: 0},
		{name: "nil_metadata", mock: &Mock{}, want: 0},
		{name: "missing_key", mock: &Mock{Spec: MockSpec{Metadata: map[string]string{"type": "mocks"}}}, want: 0},
		{name: "empty_value", mock: &Mock{Spec: MockSpec{Metadata: map[string]string{BootEpochMetadataKey: ""}}}, want: 0},
		{name: "zero", mock: &Mock{Spec: MockSpec{Metadata: map[string]string{BootEpochMetadataKey: "0"}}}, want: 0},
		{name: "one", mock: &Mock{Spec: MockSpec{Metadata: map[string]string{BootEpochMetadataKey: "1"}}}, want: 1},
		{name: "two_with_spaces", mock: &Mock{Spec: MockSpec{Metadata: map[string]string{BootEpochMetadataKey: " 2 "}}}, want: 2},
		{name: "negative_ignored", mock: &Mock{Spec: MockSpec{Metadata: map[string]string{BootEpochMetadataKey: "-1"}}}, want: 0},
		{name: "non_numeric_ignored", mock: &Mock{Spec: MockSpec{Metadata: map[string]string{BootEpochMetadataKey: "abc"}}}, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := BootEpochOf(tc.mock); got != tc.want {
				t.Fatalf("BootEpochOf() = %d, want %d", got, tc.want)
			}
		})
	}
}
