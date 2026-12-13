package n2k

import (
	"sync"
	"testing"

	"github.com/brutella/can"
	"github.com/open-ships/n2k/pgn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFilterCompilation(t *testing.T) {
	f, err := compileFilter("pgn == 127250")
	require.NoError(t, err)
	assert.NotNil(t, f)
}

func TestFilterPreOnly(t *testing.T) {
	f, err := compileFilter("pgn == 127250 && source == 3")
	require.NoError(t, err)
	assert.True(t, f.preOnly, "expression with only metadata vars should be pre-only")
	assert.False(t, f.hasPost, "should not have post filter")
	assert.NotNil(t, f.preProg, "should have pre program")
	assert.Nil(t, f.postProg, "should not have post program")

	// Passes.
	assert.True(t, f.evalPre(pgn.MessageInfo{PGN: 127250, SourceId: 3}))
	// Fails on PGN.
	assert.False(t, f.evalPre(pgn.MessageInfo{PGN: 99999, SourceId: 3}))
	// Fails on source.
	assert.False(t, f.evalPre(pgn.MessageInfo{PGN: 127250, SourceId: 7}))
}

func TestFilterPostOnly(t *testing.T) {
	f, err := compileFilter("msg.Heading > 3.14")
	require.NoError(t, err)
	assert.False(t, f.preOnly, "should not be pre-only")
	assert.True(t, f.hasPost, "should have post filter")
	assert.Nil(t, f.preProg, "should not have pre program")
	assert.NotNil(t, f.postProg, "should have post program")

	// Passes.
	info := pgn.MessageInfo{PGN: 127250}
	assert.True(t, f.evalPostWithInfo(info, map[string]any{"Heading": 4.0}))
	// Fails.
	assert.False(t, f.evalPostWithInfo(info, map[string]any{"Heading": 1.0}))
}

func TestFilterSplit(t *testing.T) {
	f, err := compileFilter("pgn == 127250 && msg.Heading > 3.14")
	require.NoError(t, err)
	assert.False(t, f.preOnly, "should not be pre-only since msg is referenced")
	assert.True(t, f.hasPost, "should have post filter")
	assert.NotNil(t, f.preProg, "should have pre program for pgn check")
	assert.NotNil(t, f.postProg, "should have post program for msg check")

	info := pgn.MessageInfo{PGN: 127250}
	wrongInfo := pgn.MessageInfo{PGN: 99999}

	// Pre-filter passes, post-filter passes.
	assert.True(t, f.evalPre(info))
	assert.True(t, f.evalPostWithInfo(info, map[string]any{"Heading": 4.0}))

	// Pre-filter fails (wrong PGN) — no need to decode.
	assert.False(t, f.evalPre(wrongInfo))

	// Pre passes but post fails.
	assert.True(t, f.evalPre(info))
	assert.False(t, f.evalPostWithInfo(info, map[string]any{"Heading": 1.0}))
}

func TestFilterOrCannotSplit(t *testing.T) {
	f, err := compileFilter("source == 3 || msg.Heading > 1.0")
	require.NoError(t, err)
	// OR cannot be split: the whole expression references msg, so it all goes to post.
	assert.False(t, f.preOnly)
	assert.True(t, f.hasPost)
	assert.Nil(t, f.preProg, "OR expression cannot be split, no pre program")
	assert.NotNil(t, f.postProg)
}

func TestFilterCaseInsensitive(t *testing.T) {
	f, err := compileFilter("msg.heading > 1.0")
	require.NoError(t, err)
	assert.True(t, f.hasPost)

	info := pgn.MessageInfo{PGN: 127250}
	fields := map[string]any{"heading": 2.0, "Heading": 2.0}
	assert.True(t, f.evalPostWithInfo(info, fields))
}

func TestFilterInvalidExpression(t *testing.T) {
	_, err := compileFilter("this is not valid CEL !!!")
	assert.Error(t, err)
}

func TestFilterDestination(t *testing.T) {
	f, err := compileFilter("destination == 255")
	require.NoError(t, err)
	assert.True(t, f.preOnly)
	assert.True(t, f.evalPre(pgn.MessageInfo{TargetId: ptrU8(255)}))
	assert.False(t, f.evalPre(pgn.MessageInfo{TargetId: ptrU8(0)}))
}

func TestFilterPriority(t *testing.T) {
	f, err := compileFilter("priority < 4")
	require.NoError(t, err)
	assert.True(t, f.preOnly)
	assert.True(t, f.evalPre(pgn.MessageInfo{Priority: ptrU8(2)}))
	assert.False(t, f.evalPre(pgn.MessageInfo{Priority: ptrU8(5)}))
}

func ptrU8(v uint8) *uint8 { return &v }

func TestStructToFilterMap(t *testing.T) {
	type testStruct struct {
		info      pgn.MessageInfo // unexported, like real PGN structs
		Heading   *float32
		Deviation *float32
		Sid       *uint8
		Reference string
	}

	heading := float32(1.57)
	sid := uint8(42)
	s := testStruct{
		info:      pgn.MessageInfo{PGN: 127250},
		Heading:   &heading,
		Deviation: nil, // nil pointer, should be skipped
		Sid:       &sid,
		Reference: "Magnetic",
	}

	m := structToFilterMap(s)

	// info (unexported) should be skipped.
	_, hasInfo := m["info"]
	assert.False(t, hasInfo, "unexported info field should be skipped")

	// Heading should be present with both cases.
	assert.InDelta(t, 1.57, m["Heading"], 0.01)
	assert.InDelta(t, 1.57, m["heading"], 0.01)

	// Deviation (nil pointer) should be absent.
	_, hasDev := m["Deviation"]
	assert.False(t, hasDev, "nil pointer field should be skipped")

	// Sid should be present as int64.
	assert.Equal(t, int64(42), m["Sid"])
	assert.Equal(t, int64(42), m["sid"])

	// Reference should be present.
	assert.Equal(t, "Magnetic", m["Reference"])
	assert.Equal(t, "Magnetic", m["reference"])
}

func TestStructToFilterMapPointer(t *testing.T) {
	type simple struct {
		Value *float64
	}
	v := 3.14
	m := structToFilterMap(&simple{Value: &v})
	assert.Equal(t, 3.14, m["Value"])
}

func TestStructToFilterMapNonStruct(t *testing.T) {
	m := structToFilterMap(42)
	assert.Nil(t, m)
}

// Compare every partition with CEL's original expression, independent of the
// optimizer's string reconstruction and evaluation paths.
func TestFilterPartitionPreservesBooleanPrecedence(t *testing.T) {
	expressions := []string{
		"(pgn == 127250 || pgn == 129025) && source == 42",
		"source == 42 && (pgn == 127250 || pgn == 129025)",
		"(pgn == 127250 ? source == 42 : source == 99) && priority == 3",
		"(pgn == 127250 || source == 42) && (priority == 3 || destination == 99)",
	}
	env, err := newFullEnv()
	require.NoError(t, err)
	for _, expr := range expressions {
		t.Run(expr, func(t *testing.T) {
			f, err := compileFilter(expr)
			require.NoError(t, err)
			ast, issues := env.Compile(expr)
			require.NoError(t, issues.Err())
			original, err := env.Program(ast)
			require.NoError(t, err)
			for _, number := range []uint32{127250, 129025, 126998} {
				for _, source := range []uint8{42, 99} {
					for _, priority := range []uint8{3, 6} {
						info := pgn.MessageInfo{PGN: number, SourceId: source, Priority: pgn.Priority(priority)}
						expected, _, err := original.Eval(map[string]any{"pgn": int64(number), "source": int64(source), "priority": int64(priority), "destination": int64(255)})
						require.NoError(t, err)
						require.Equal(t, expected.Value(), f.evalPre(info), "info: %+v", info)
					}
				}
			}
		})
	}
	for _, expr := range []string{"pgn", "[1, 2]", "'true'"} {
		_, err := compileFilter(expr)
		require.ErrorContains(t, err, "must return bool")
	}
}

func TestFilterDynamicBooleanRemainsSupported(t *testing.T) {
	f, err := compileFilter("msg.Enabled")
	require.NoError(t, err)
	info := pgn.MessageInfo{PGN: 127250}
	require.True(t, f.evalPostWithInfo(info, map[string]any{"Enabled": true}))
	require.False(t, f.evalPostWithInfo(info, map[string]any{"Enabled": false}))
	require.False(t, f.evalPostWithInfo(info, map[string]any{"Enabled": 1}))
}

func TestFilterMixedCaseAndVisibility(t *testing.T) {
	info := pgn.MessageInfo{PGN: 127250}
	fields := structToFilterMap(&pgn.VesselHeading{Info: info, Heading: new(uint64(123))})
	for _, expr := range []string{
		"msg.hEaDiNg == 123", "msg.HEADING == 123", "msg['heAdIng'] == 123",
		"msg['HEA' + 'ding'] == 123", "has(msg.HEADing)", "'heAdIng' in msg",
		"!has(msg.Deviation)", "!has(msg.INFO)",
	} {
		t.Run(expr, func(t *testing.T) {
			f, err := compileFilter(expr)
			require.NoError(t, err)
			require.True(t, f.evalPostWithInfo(info, fields))
		})
	}
	require.NotContains(t, fields, "Info")
	require.NotContains(t, structToFilterMap(&pgn.BGKeyValueData{}), "Repeating1")
}

func TestClientReusesCompiledFilter(t *testing.T) {
	c, err := NewClient(t.Context(), Replay(nil), Filter("msg.HEADING == 1"))
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close()) }()
	require.NotNil(t, c.cfg.compiledFilter)
	for range 2 {
		p, err := newReadPipeline(t.Context(), c.cfg, nil)
		require.NoError(t, err)
		require.Same(t, c.cfg.compiledFilter, p.filter)
	}
	live, _, _ := newCitizenClient(t, Filter("pgn == 127250"))
	require.Same(t, live.cfg.compiledFilter, live.pipeline.filter)
	require.Nil(t, live.system.pipeline.filter)
}

func TestConcurrentReplayFilter(t *testing.T) {
	c, err := NewClient(t.Context(), Replay([]can.Frame{vesselHeadingFrame(t)}), Filter("pgn == 127250 && msg.hEaDiNg == 15708"))
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close()) }()
	var readers sync.WaitGroup
	for range 16 {
		readers.Go(func() {
			s := c.Scanner()
			defer func() { assert.NoError(t, s.Close()) }()
			if assert.True(t, s.Next()) {
				*s.Message().(*pgn.VesselHeading).Heading = 0
			}
			assert.False(t, s.Next())
			assert.NoError(t, s.Err())
		})
	}
	readers.Wait()
}
