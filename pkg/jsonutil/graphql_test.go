package jsonutil_test

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/hasura/go-graphql-client"
	"github.com/hasura/go-graphql-client/pkg/jsonutil"
)

func TestUnmarshalGraphQL(t *testing.T) {
	/*
		query {
			me {
				name
				height
			}
		}
	*/
	type query struct {
		Me struct {
			Name   string
			Height float64
		}
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"me": {
			"name": "Luke Skywalker",
			"height": 1.72
		}
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	var want query
	want.Me.Name = "Luke Skywalker"
	want.Me.Height = 1.72
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_graphqlTag(t *testing.T) {
	type query struct {
		Foo string `graphql:"baz"`
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"baz": "bar"
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := query{
		Foo: "bar",
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_jsonTag(t *testing.T) {
	type query struct {
		Foo string `json:"baz"`
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"foo": "bar"
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := query{
		Foo: "bar",
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_jsonRawTag(t *testing.T) {
	type query struct {
		Data    json.RawMessage
		Another string
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"Data": { "foo":"bar" },
		"Another" : "stuff"
        }`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := query{
		Another: "stuff",
		Data:    []byte(`{"foo":"bar"}`),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("not equal: %v %v", want, got)
	}
}

func TestUnmarshalGraphQL_fieldAsScalar(t *testing.T) {
	type query struct {
		Data    json.RawMessage  `scalar:"true"`
		DataPtr *json.RawMessage `scalar:"true"`
		Another string
		Tags    map[string]int `scalar:"true"`
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
                "Data" : {"ValA":1,"ValB":"foo"},
                "DataPtr" : {"ValC":3,"ValD":false},
		"Another" : "stuff",
                "Tags": {
                    "keyA": 2,
                    "keyB": 3
                }
        }`), &got)
	if err != nil {
		t.Fatal(err)
	}
	dataPtr := json.RawMessage(`{"ValC":3,"ValD":false}`)
	want := query{
		Data:    json.RawMessage(`{"ValA":1,"ValB":"foo"}`),
		DataPtr: &dataPtr,
		Another: "stuff",
		Tags: map[string]int{
			"keyA": 2,
			"keyB": 3,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("not equal: %v %v", want, got)
	}
}

func TestUnmarshalGraphQL_orderedMap(t *testing.T) {
	type query [][2]interface{}
	got := query{
		{"foo", ""},
	}
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"foo": "bar"
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := query{
		{"foo", "bar"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("not equal: %v != %v", got, want)
	}
}

func TestUnmarshalGraphQL_orderedMapAlias(t *testing.T) {
	type Update struct {
		Name string `graphql:"name"`
	}
	got := [][2]interface{}{
		{"update0:update(name:$name0)", &Update{}},
		{"update1:update(name:$name1)", &Update{}},
	}
	err := jsonutil.UnmarshalGraphQL([]byte(`{
      "update0": {
        "name": "grihabor"
      },
      "update1": {
        "name": "diman"
      }
}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]interface{}{
		{"update0:update(name:$name0)", &Update{Name: "grihabor"}},
		{"update1:update(name:$name1)", &Update{Name: "diman"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("not equal: %v != %v", got, want)
	}
}

func TestUnmarshalGraphQL_array(t *testing.T) {
	type query struct {
		Foo []string
		Bar []string
		Baz []string
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"foo": [
			"bar",
			"baz"
		],
		"bar": [],
		"baz": null
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := query{
		Foo: []string{"bar", "baz"},
		Bar: []string{},
		Baz: []string(nil),
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

// When unmarshaling into an array, its initial value should be overwritten
// (rather than appended to).
func TestUnmarshalGraphQL_arrayReset(t *testing.T) {
	got := []string{"initial"}
	err := jsonutil.UnmarshalGraphQL([]byte(`["bar", "baz"]`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"bar", "baz"}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

// Issue https://github.com/hasura/go-graphql-client/issues/183.
// Reusing a result variable must work regardless of its current length.
func TestUnmarshalGraphQL_reusedDestinationSlice(t *testing.T) {
	for _, size := range []int{0, 1, 2, 3} {
		for _, tc := range []struct {
			input string
			want  [][]string
		}{
			{`{"stuff":[["a"],["b","c"]]}`, [][]string{{"a"}, {"b", "c"}}},
			{`{"stuff":[]}`, [][]string{}},
		} {
			var got struct{ Stuff [][]string }
			got.Stuff = make([][]string, size)

			err := jsonutil.UnmarshalGraphQL([]byte(tc.input), &got)
			if err != nil {
				t.Fatalf("length %d, input %s: %v", size, tc.input, err)
			}

			if !reflect.DeepEqual(got.Stuff, tc.want) {
				t.Errorf("length %d, input %s: got %v, want %v", size, tc.input, got.Stuff, tc.want)
			}
		}
	}
}

// Leftover items in a reused destination must not be shared between decoded items.
func TestUnmarshalGraphQL_reusedDestinationPointers(t *testing.T) {
	type profile struct{ Bio string }

	type user struct {
		Name    string
		Profile *profile
	}

	t.Run("values", func(t *testing.T) {
		var got struct{ Users []user }

		for _, input := range []string{
			`{"users":[{"name":"a","profile":{"bio":"A"}}]}`,
			`{"users":[{"name":"x","profile":{"bio":"X"}},{"name":"y","profile":{"bio":"Y"}}]}`,
		} {
			if err := jsonutil.UnmarshalGraphQL([]byte(input), &got); err != nil {
				t.Fatal(err)
			}
		}

		want := []user{{"x", &profile{"X"}}, {"y", &profile{"Y"}}}
		if !reflect.DeepEqual(got.Users, want) {
			t.Errorf(
				"got %+v %+v, want %+v %+v",
				*got.Users[0].Profile,
				*got.Users[1].Profile,
				*want[0].Profile,
				*want[1].Profile,
			)
		}

		if got.Users[0].Profile == got.Users[1].Profile {
			t.Error("decoded items share a profile pointer")
		}
	})

	t.Run("pointers", func(t *testing.T) {
		var got struct{ Users []*user }

		err := jsonutil.UnmarshalGraphQL(
			[]byte(`{"users":[{"name":"a","profile":{"bio":"A"}}]}`),
			&got,
		)
		if err != nil {
			t.Fatal(err)
		}

		previous := got.Users

		err = jsonutil.UnmarshalGraphQL(
			[]byte(`{"users":[{"name":"x","profile":{"bio":"X"}},{"name":"y","profile":null}]}`),
			&got,
		)
		if err != nil {
			t.Fatal(err)
		}

		want := []*user{{"x", &profile{"X"}}, {"y", nil}}
		if !reflect.DeepEqual(got.Users, want) {
			t.Errorf("got %+v %+v, want %+v %+v", *got.Users[0], *got.Users[1], *want[0], *want[1])
		}

		if got.Users[0] == got.Users[1] {
			t.Error("decoded items share a pointer")
		}

		if wantPrevious := []*user{
			{"a", &profile{"A"}},
		}; !reflect.DeepEqual(
			previous,
			wantPrevious,
		) {
			t.Errorf("previous result was modified: %+v", *previous[0])
		}
	})

	t.Run("nested slices", func(t *testing.T) {
		var got struct{ Users []struct{ Tags []string } }

		for _, input := range []string{
			`{"users":[{"tags":["a","b"]},{"tags":["c"]}]}`,
			`{"users":[{"tags":["x"]},{"tags":[]},{"tags":["y","z"]}]}`,
		} {
			if err := jsonutil.UnmarshalGraphQL([]byte(input), &got); err != nil {
				t.Fatal(err)
			}
		}

		want := []struct{ Tags []string }{{[]string{"x"}}, {[]string{}}, {[]string{"y", "z"}}}
		if !reflect.DeepEqual(got.Users, want) {
			t.Errorf("got %+v, want %+v", got.Users, want)
		}
	})
}

// Element types whose shape lives in the value still use index 0 as the template.
func TestUnmarshalGraphQL_valueTemplates(t *testing.T) {
	t.Run("interface", func(t *testing.T) {
		got := struct{ Foo []any }{Foo: []any{0}}

		err := jsonutil.UnmarshalGraphQL([]byte(`{"foo":[1,2]}`), &got)
		if err != nil {
			t.Fatal(err)
		}

		if want := []any{1, 2}; !reflect.DeepEqual(got.Foo, want) {
			t.Errorf("got %#v, want %#v", got.Foo, want)
		}
	})

	t.Run("struct containing an ordered map", func(t *testing.T) {
		type item struct{ M [][2]any }

		got := struct{ Items []item }{Items: []item{{M: [][2]any{{"name", ""}}}}}

		err := jsonutil.UnmarshalGraphQL([]byte(`{"items":[{"m":{"name":"a"}}]}`), &got)
		if err != nil {
			t.Fatal(err)
		}

		if want := []item{{M: [][2]any{{"name", "a"}}}}; !reflect.DeepEqual(got.Items, want) {
			t.Errorf("got %v, want %v", got.Items, want)
		}
	})

	t.Run("multiple templates", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			dst  any
			want string
		}{
			{
				"interface",
				&struct{ Foo []any }{Foo: []any{0, "string"}},
				"template slice of []interface {} can only have 1 item, got 2; reset it to a single template item",
			},
			{
				"ordered map",
				&struct{ Foo [][][2]any }{Foo: [][][2]any{{{"name", ""}}, {{"name", ""}}}},
				"template slice of [][][2]interface {} can only have 1 item, got 2; reset it to a single template item",
			},
		} {
			err := jsonutil.UnmarshalGraphQL([]byte(`{"foo":[]}`), tc.dst)
			if err == nil || err.Error() != tc.want {
				t.Errorf("%s: got %v, want %q", tc.name, err, tc.want)
			}
		}
	})
}

func TestUnmarshalGraphQL_recursiveType(t *testing.T) {
	type node struct {
		Name     string
		Children []*node
	}

	var got struct{ Nodes []node }

	err := jsonutil.UnmarshalGraphQL(
		[]byte(`{"nodes":[{"name":"a","children":[{"name":"b","children":[]}]}]}`),
		&got,
	)
	if err != nil {
		t.Fatal(err)
	}

	want := []node{{Name: "a", Children: []*node{{Name: "b", Children: []*node{}}}}}
	if !reflect.DeepEqual(got.Nodes, want) {
		t.Errorf("got %+v, want %+v", got.Nodes, want)
	}
}

func TestUnmarshalGraphQL_objectArray(t *testing.T) {
	type query struct {
		Foo []struct {
			Name string
		}
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"foo": [
			{"name": "bar"},
			{"name": "baz"}
		]
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := query{
		Foo: []struct{ Name string }{
			{"bar"},
			{"baz"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_orderedMapArray(t *testing.T) {
	type query struct {
		Foo [][][2]interface{}
	}
	got := query{
		Foo: [][][2]interface{}{
			{{"name", ""}},
		},
	}
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"foo": [
			{"name": "bar"},
			{"name": "baz"}
		]
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := query{
		Foo: [][][2]interface{}{
			{{"name", "bar"}},
			{{"name", "baz"}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_pointer(t *testing.T) {
	s := "will be overwritten"
	foo := "foo"
	type query struct {
		Foo *string
		Bar *string
	}
	var got query
	got.Bar = &s // Test that got.Bar gets set to nil.
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"foo": "foo",
		"bar": null
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := query{
		Foo: &foo,
		Bar: nil,
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_objectPointerArray(t *testing.T) {
	bar := "bar"
	baz := "baz"
	type query struct {
		Foo []*struct {
			Name *string
		}
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"foo": [
			{"name": "bar"},
			null,
			{"name": "baz"}
		]
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := query{
		Foo: []*struct{ Name *string }{
			{&bar},
			nil,
			{&baz},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_orderedMapNullInArray(t *testing.T) {
	type query struct {
		Foo [][][2]interface{}
	}
	got := query{
		Foo: [][][2]interface{}{
			{{"name", ""}},
		},
	}
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"foo": [
			{"name": "bar"},
			null,
			{"name": "baz"}
		]
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := query{
		Foo: [][][2]interface{}{
			{{"name", "bar"}},
			nil,
			{{"name", "baz"}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_pointerWithInlineFragment(t *testing.T) {
	type actor struct {
		User struct {
			DatabaseID uint64
		} `graphql:"... on User"`
		Login string
	}
	type query struct {
		Author actor
		Editor *actor
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"author": {
			"databaseId": 1,
			"login": "test1"
		},
		"editor": {
			"databaseId": 2,
			"login": "test2"
		}
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	var want query
	want.Author = actor{
		User:  struct{ DatabaseID uint64 }{1},
		Login: "test1",
	}
	want.Editor = &actor{
		User:  struct{ DatabaseID uint64 }{2},
		Login: "test2",
	}

	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_unexportedField(t *testing.T) {
	type query struct {
		foo *string
	}
	q := new(query)
	err := jsonutil.UnmarshalGraphQL([]byte(`{"foo": "bar"}`), q)
	if err == nil {
		t.Fatal("got error: nil, want: non-nil")
	}
	if got, want := err.Error(), "struct field for \"foo\" doesn't exist in any of 1 places to unmarshal"; got != want {
		t.Errorf("got error: %v, want: %v", got, want)
	}
	if q.foo != nil {
		t.Errorf("expected foo = nil, got: %v", q.foo)
	}
}

func TestUnmarshalGraphQL_multipleValues(t *testing.T) {
	type query struct {
		Foo *string
	}
	err := jsonutil.UnmarshalGraphQL([]byte(`{"foo": "bar"}{"foo": "baz"}`), new(query))
	if err == nil {
		t.Fatal("got error: nil, want: non-nil")
	}
	if got, want := err.Error(), "invalid token '{' after top-level value"; got != want {
		t.Errorf("got error: %v, want: %v", got, want)
	}
}

func TestUnmarshalGraphQL_multipleValuesInOrderedMap(t *testing.T) {
	type query [][2]interface{}
	q := query{{"foo", ""}}
	err := jsonutil.UnmarshalGraphQL([]byte(`{"foo": "bar"}{"foo": "baz"}`), &q)
	if err == nil {
		t.Fatal("got error: nil, want: non-nil")
	}
	if got, want := err.Error(), "invalid token '{' after top-level value"; got != want {
		t.Errorf("got error: %v, want: %v", got, want)
	}
}

func TestUnmarshalGraphQL_directives(t *testing.T) {
	/*
		query {
			me {
				name @include(if: true)
				height @skip(if: false)
			}
		}
	*/
	type query struct {
		Me struct {
			Name   graphql.String `graphql:"name @include(if: true)"`
			Height graphql.Float  `graphql:"height @skip(if: false)"`
		}
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"me": {
			"name": "Luke Skywalker",
			"height": 1.72
		}
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	var want query
	want.Me.Name = "Luke Skywalker"
	want.Me.Height = 1.72
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_union(t *testing.T) {
	/*
		{
			__typename
			... on ClosedEvent {
				createdAt
				actor {login}
			}
			... on ReopenedEvent {
				createdAt
				actor {login}
			}
		}
	*/
	type actor struct{ Login string }
	type closedEvent struct {
		Actor     actor
		CreatedAt time.Time
	}
	type reopenedEvent struct {
		Actor     actor
		CreatedAt time.Time
	}
	type issueTimelineItem struct {
		Typename      string        `graphql:"__typename"`
		ClosedEvent   closedEvent   `graphql:"... on ClosedEvent"`
		ReopenedEvent reopenedEvent `graphql:"... on ReopenedEvent"`
	}
	var got issueTimelineItem
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"__typename": "ClosedEvent",
		"createdAt": "2017-06-29T04:12:01Z",
		"actor": {
			"login": "shurcooL-test"
		}
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := issueTimelineItem{
		Typename: "ClosedEvent",
		ClosedEvent: closedEvent{
			Actor: actor{
				Login: "shurcooL-test",
			},
			CreatedAt: time.Unix(1498709521, 0).UTC(),
		},
		// ReopenedEvent should be an empty struct because the named type in the message
		// (`__typename`) which should be filled  in is `ClosedEvent`, so ReopenedEvent should not
		// be populated.
		ReopenedEvent: reopenedEvent{},
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_unionpointers(t *testing.T) {
	/*
		{
			__typename
			... on ClosedEvent {
				createdAt
				actor {login}
			}
			... on ReopenedEvent {
				createdAt
				actor {login}
			}
		}
	*/
	type actor struct{ Login string }
	type closedEvent struct {
		Actor     actor
		CreatedAt time.Time
	}
	type reopenedEvent struct {
		Actor     actor
		CreatedAt time.Time
	}
	type issueTimelineItem struct {
		Typename      string         `graphql:"__typename"`
		ClosedEvent   *closedEvent   `graphql:"... on ClosedEvent"`
		ReopenedEvent *reopenedEvent `graphql:"... on ReopenedEvent"`
	}
	var got issueTimelineItem
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"__typename": "ClosedEvent",
		"createdAt": "2017-06-29T04:12:01Z",
		"actor": {
			"login": "shurcooL-test"
		}
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := issueTimelineItem{
		Typename: "ClosedEvent",
		ClosedEvent: &closedEvent{
			Actor: actor{
				Login: "shurcooL-test",
			},
			CreatedAt: time.Unix(1498709521, 0).UTC(),
		},
		// ReopenedEvent should be nil because the named type in the message (`__typename`) which
		// should be filled  in is `ClosedEvent`, so ReopenedEvent should not be populated.
		ReopenedEvent: nil,
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}

func TestUnmarshalGraphQL_orderedMapUnion(t *testing.T) {
	/*
		{
			__typename
			... on ClosedEvent {
				createdAt
				actor {login}
			}
			... on ReopenedEvent {
				createdAt
				actor {login}
			}
		}
	*/
	actor := [][2]any{{"login", ""}}
	closedEvent := [][2]any{{"actor", actor}, {"createdAt", time.Time{}}}
	reopenedEvent := [][2]any{{"actor", actor}, {"createdAt", time.Time{}}}
	got := [][2]any{
		{"__typename", ""},
		{"... on ClosedEvent", closedEvent},
		{"... on ReopenedEvent", reopenedEvent},
	}
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"__typename": "ClosedEvent",
		"createdAt": "2017-06-29T04:12:01Z",
		"actor": {
			"login": "shurcooL-test"
		}
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	want := [][2]any{
		{"__typename", "ClosedEvent"},
		{"... on ClosedEvent", [][2]any{
			{"actor", [][2]any{{"login", "shurcooL-test"}}},
			{"createdAt", time.Unix(1498709521, 0).UTC()},
		}},
		// ReopenedEvent is expected to be the "empty" reopenedEvent because the __typename
		// indicates that only ClosedEvent should be "filled in". This causes ReopenedEvent to be
		// ignored and not changed
		{"... on ReopenedEvent", reopenedEvent},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("not equal:\ngot: %v\nwant: %v", got, want)
		createdAt := got[1][1].([][2]any)[1]
		t.Logf("key: %s, type: %v", createdAt[0], reflect.TypeOf(createdAt[1]))
	}
}

// Issue https://github.com/shurcooL/githubv4/issues/18.
func TestUnmarshalGraphQL_arrayInsideInlineFragment(t *testing.T) {
	/*
		query {
			search(type: ISSUE, first: 1, query: "type:pr repo:owner/name") {
				nodes {
					... on PullRequest {
						commits(last: 1) {
							nodes {
								url
							}
						}
					}
				}
			}
		}
	*/
	type query struct {
		Search struct {
			Nodes []struct {
				PullRequest struct {
					Commits struct {
						Nodes []struct {
							URL string `graphql:"url"`
						}
					} `graphql:"commits(last: 1)"`
				} `graphql:"... on PullRequest"`
			}
		} `graphql:"search(type: ISSUE, first: 1, query: \"type:pr repo:owner/name\")"`
	}
	var got query
	err := jsonutil.UnmarshalGraphQL([]byte(`{
		"search": {
			"nodes": [
				{
					"commits": {
						"nodes": [
							{
								"url": "https://example.org/commit/49e1"
							}
						]
					}
				}
			]
		}
	}`), &got)
	if err != nil {
		t.Fatal(err)
	}
	var want query
	want.Search.Nodes = make([]struct {
		PullRequest struct {
			Commits struct {
				Nodes []struct {
					URL string `graphql:"url"`
				}
			} `graphql:"commits(last: 1)"`
		} `graphql:"... on PullRequest"`
	}, 1)
	want.Search.Nodes[0].PullRequest.Commits.Nodes = make([]struct {
		URL string `graphql:"url"`
	}, 1)
	want.Search.Nodes[0].PullRequest.Commits.Nodes[0].URL = "https://example.org/commit/49e1"
	if !reflect.DeepEqual(got, want) {
		t.Error("not equal")
	}
}
