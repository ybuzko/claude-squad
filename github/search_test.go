package github

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSearch(t *testing.T) {
	prs, next, err := parseSearch([]byte(`{"data":{"search":{"pageInfo":{"hasNextPage":true,"endCursor":"c1"},"nodes":[
		{"url":"u1","number":1,"title":"t","headRefName":"b","headRefOid":"s","isDraft":true,"viewerDidAuthor":false,"author":{"login":"a"}},
		{},
		{"url":"u2","number":2,"title":"t2","viewerDidAuthor":true,"author":null}]}}}`))
	require.NoError(t, err)
	assert.Equal(t, "c1", next)
	assert.Equal(t, []OpenPR{
		{URL: "u1", Number: 1, Title: "t", Branch: "b", HeadSHA: "s", Author: "a", Draft: true},
		{URL: "u2", Number: 2, Title: "t2", Author: "a deleted account", Mine: true},
	}, prs)

	_, next, err = parseSearch([]byte(`{"data":{"search":{"pageInfo":{"hasNextPage":false,"endCursor":"c2"},"nodes":[]}}}`))
	require.NoError(t, err)
	assert.Empty(t, next)
}
