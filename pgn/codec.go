package pgn

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"sort"
	"strconv"
	"sync"

	"github.com/open-ships/n2k/internal/pgnschema"
)

// This file implements the metadata-driven PGN codec. Generated PGN structs
// delegate their DecodePayload/EncodePayload methods to decodeFields and
// encodeFields, which interpret the field metadata registered for the struct
// type (structInfoLookup) instead of relying on generated per-field code.
//
// Field semantics follow the upstream source schema:
//   - Numeric fields with a schema-declared unknown value decode it to nil.
//     Lookup-family fields retain their raw ordinals, including sentinels.
//   - Fields carrying a Match value select PGN variants: decoding validates
//     every Match field at its absolute bit offset before any sequential
//     read, and a mismatch returns an error so dispatch can try the next
//     candidate struct.
//   - Repeating field sets decode into Repeating1/Repeating2 slice fields.
//     The count field belongs to the enclosing message or table and supplies
//     the iteration count; a null or absent count means read until the
//     payload is exhausted. Encoding derives the count field from the slice
//     length, overriding any user-set value.
//   - Variable-length binary fields resolve their width at runtime. A
//     BitLengthField reference names an earlier field whose decoded value is
//     the width in BITS (the upstream fields read "Number of Bits in Binary
//     Data Field"). A DYNAMIC_FIELD_VALUE without such a reference takes its
//     width in BYTES from the nearest preceding DYNAMIC_FIELD_LENGTH field.
//     Encoding retains a declared bit count that fits the data slice and
//     derives byte-aligned lengths when the slice changes size.

// fieldKind selects the decode/encode strategy for one field descriptor.
type fieldKind uint8

const (
	// fieldKindReserved skips bits on decode and writes all-ones on encode.
	fieldKindReserved fieldKind = iota
	// fieldKindSpare skips bits on decode and writes zeros on encode.
	fieldKindSpare
	// fieldKindFixedString is a fixed-width padded string (STRING_FIX).
	fieldKindFixedString
	// fieldKindLengthString is a length-prefixed string (STRING_LZ).
	fieldKindLengthString
	// fieldKindControlString is a length+control prefixed string (STRING_LAU).
	fieldKindControlString
	// fieldKindBinary is an opaque byte field (BINARY, VARIABLE,
	// DYNAMIC_FIELD_VALUE), fixed or variable width.
	fieldKindBinary
	// fieldKindFloat is an IEEE 754 single-precision float (FLOAT).
	fieldKindFloat
	// fieldKindDecimal holds decimal digit pairs as text, retaining leading zeros.
	fieldKindDecimal
	// fieldKindMatch is a numeric field with a variant-selecting Match value.
	fieldKindMatch
	// fieldKindLookup is an enumeration field: raw values survive decoding
	// because every bit pattern has a defined meaning.
	fieldKindLookup
	// fieldKindNullableNumber is a plain number with schema-declared null
	// sentinel detection.
	fieldKindNullableNumber
	// fieldKindRawNumber is a number with no declared null sentinel.
	fieldKindRawNumber
)

// fieldCondition selects whether a field is present in the wire payload.
// Conditions are compiled from the source metadata so an unknown predicate
// cannot be silently ignored.
type fieldCondition uint8

const (
	conditionAlways fieldCondition = iota
	conditionPGNIsProprietary
)

// planField is one compiled field of a codecPlan.
type planField struct {
	// order is the 1-based metadata field order.
	order int
	// name is the human-readable metadata field name used in validation errors.
	name string
	// kind selects the decode/encode strategy.
	kind fieldKind
	// fieldIndex is the reflect field index in the containing struct
	// (parent struct for fixed fields, element struct for group fields).
	// It is -1 for reserved and spare fields, which have no struct field.
	fieldIndex int
	// bitLength is the field width in bits. For binary fields it is the
	// raw (not byte-aligned) fixed width -- upstream packs binary fields
	// bit-exact, so a narrower-than-byte width must not consume extra
	// padding bits -- or 0 when the width is variable.
	bitLength uint16
	// signed selects *int64 storage, following the schema's physical sign.
	signed bool
	// encoding names an optional string character repertoire.
	encoding string
	// These select a DECIMAL field whose final zero is significant.
	trailingZeroIsDigitField *int
	trailingZeroIsDigitValue *int
	// condition controls whether this field occupies space in the payload.
	condition fieldCondition
	// resolution and offset convert raw numeric ticks to physical values for
	// source-schema range validation.
	resolution float64
	offset     float64
	rangeMin   *float64
	rangeMax   *float64
	// sentinels are explicit special raw values permitted outside the normal
	// physical range (out-of-range, reserved, and unknown states).
	sentinels map[int64]struct{}
	// match is the variant-selecting value for fieldKindMatch fields.
	match *int
	// refOrder is the order of the field holding this binary field's width
	// in bits (metadata BitLengthField), or 0.
	refOrder int
	refIndex int // struct index of the bit count in the same field set
	// dynLenOrder is the order of the preceding DYNAMIC_FIELD_LENGTH field
	// holding this binary field's width in bytes, or 0.
	dynLenOrder int
	// dynLenOverhead counts record header bytes already consumed before the value.
	dynLenOverhead uint64
	// commandedParameter resolves a group-function value from the commanded
	// PGN's field immediately preceding this value. trailingBinary consumes a
	// final opaque field whose extent is fixed by the payload boundary.
	commandedParameter bool
	trailingBinary     bool
}

// ErrUnsupportedField means metadata cannot determine a field's wire extent.
// DecodePayload retains the partial message and records this in DecodeIssues.
var ErrUnsupportedField = errors.New("unsupported dynamic field")

// planGroup is a compiled repeating field set.
type planGroup struct {
	// sliceIndex is the reflect field index of the RepeatingN slice in the
	// parent struct.
	sliceIndex int
	// elemType is the slice element struct type.
	elemType reflect.Type
	// countOrder is the order of the enclosing field that carries the group
	// count, or 0 when the group repeats until the payload is exhausted.
	countOrder int
	recordPlan
}

// planStep is one decode/encode step: exactly one of field or group is set.
type planStep struct {
	field *planField
	group *planGroup
}

// codecPlan is the compiled decode/encode program for one PGN struct type.
type codecPlan struct {
	info *PgnInfo
	recordPlan
}

// A fixed record needs no per-message maps. Resolve dependencies once when
// compiling each message and repeating set, including nested records.
type recordPlan struct {
	steps          []planStep
	needsRaw       bool
	needsOverrides bool
}

func planRecord(steps []planStep) recordPlan {
	plan := recordPlan{steps: steps}
	for _, step := range steps {
		if group := step.group; group != nil {
			plan.needsOverrides = plan.needsOverrides || group.countOrder != 0
			plan.needsRaw = plan.needsRaw || group.needsRaw
			continue
		}
		f := step.field
		if f.refOrder != 0 || f.dynLenOrder != 0 {
			plan.needsOverrides = true
		}
		if f.condition != conditionAlways || f.commandedParameter || f.trailingZeroIsDigitField != nil {
			plan.needsRaw = true
		}
	}
	return plan
}

// codecPlanCache maps reflect struct types to compiled plans. Plans are
// immutable once built, so a lock-free sync.Map suffices.
var codecPlanCache sync.Map // reflect.Type -> *codecPlan

// decodeFields decodes payload into m using the field metadata registered for
// m's struct type. It performs Match-field validation (returning an error so
// dispatch can try the next candidate), reads numeric fields with null-sentinel
// detection, expands repeating field sets into slice fields, and resolves
// variable-length binary fields via their length-field references.
func decodeFields(m PGN, payload []uint8) error {
	if len(payload) > maxPayloadBytes {
		return errPayloadTooLarge
	}
	plan, err := codecPlanForMessage(m)
	if err != nil {
		return err
	}
	if err := plan.info.matchPayload(payload); err != nil {
		if err == errVariantMismatch {
			return fmt.Errorf("match failed for %s", plan.info.Description)
		}
		return err
	}
	// An existing receiver must remain unchanged on failure. Absent fields
	// in the new payload must not retain any previous values.
	original := reflect.ValueOf(m).Elem()
	fresh := reflect.New(original.Type())
	if err := decodeFresh(fresh.Interface().(PGN), plan, m.MessageInfo(), payload); err != nil {
		return err
	}
	original.Set(fresh.Elem())
	return nil
}

// decodeFresh takes an empty, unpublished message. The variant dispatcher
// already constructed one, so it can decode directly into that instance.
func decodeFresh(m PGN, plan *codecPlan, info MessageInfo, payload []byte) error {
	info.rawPayload = payload
	info.rawCanonical = nil
	info.DecodeIssues = plan.info.CodecLimitations
	info = info.Clone()
	m.SetMessageInfo(info)
	err := decodeRecord(m, plan, payload)
	if errors.Is(err, ErrUnsupportedField) {
		info.DecodeIssues = append(info.DecodeIssues, err.Error())
	} else if err != nil {
		return err
	}
	// The writer is finished. Its buffer now belongs to the message.
	if canonical, err := encodeRecord(m, plan, false); err == nil {
		info.rawCanonical = canonical
	}
	m.SetMessageInfo(info)
	return nil
}

func decodeRecord(m PGN, plan *codecPlan, payload []byte) error {
	target := reflect.ValueOf(m).Elem()
	stream := NewPgnDataStream(payload)
	var raws map[int]uint64
	if plan.needsRaw || plan.needsOverrides {
		raws = make(map[int]uint64)
	}
	steps := plan.steps
	alarm, isAlarm := m.(*SimnetAlarmMessage)
	compact := isAlarm && compactAlarmRecord(payload)
	if compact {
		steps = steps[:4]
	}
	for _, step := range steps {
		if step.group != nil {
			done, err := decodeGroup(stream, step.group, target, raws)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
			continue
		}
		included, err := conditionSatisfied(step.field.condition, raws)
		if err != nil {
			return fmt.Errorf("field %d (%s): %w", step.field.order, step.field.name, err)
		}
		if !included {
			continue
		}
		if err := decodeField(stream, step.field, target, raws); err != nil {
			return err
		}
		if stream.isEOF() {
			// Payloads may legitimately end early; trailing fields stay nil.
			return nil
		}
	}
	if compact {
		alarm.B, alarm.C = new(uint64(payload[4])), new(uint64(payload[5]))
		var err error
		alarm.Text, err = stream.readStringWithLengthAndControl()
		return err
	}
	return nil
}

// encodeFields is the inverse of decodeFields: it writes every field in
// metadata order, writing null sentinels for nil numeric fields, Match values
// for nil match fields, deriving repeating-set count fields from slice
// lengths, and deriving variable-length binary length fields from the data
// slice length.
//
// When m was produced by decodeFields, untouched fields return the original
// wire payload exactly, including reserved bits and trailing filler. If any
// decoded field changes, the current field values are encoded instead.
func encodeFields(m PGN) ([]uint8, error) {
	if isNilMessage(m) {
		return nil, errors.New("nil PGN message")
	}
	info := m.MessageInfo()
	if info.rawCanonical != nil {
		current, err := encodeCurrentFieldsMode(m, false)
		if err == nil && bytes.Equal(current, info.rawCanonical) {
			return append([]uint8(nil), info.rawPayload...), nil
		}
	}
	return encodeCurrentFields(m)
}

func encodeCurrentFields(m PGN) ([]uint8, error) {
	return encodeCurrentFieldsMode(m, true)
}

// Canonicalization observes decoded fields, including invalid physical values.
// Outbound validation applies only after a mutation or to newly authored data.
func encodeCurrentFieldsMode(m PGN, validate bool) ([]uint8, error) {
	plan, err := codecPlanForMessage(m)
	if err != nil {
		return nil, err
	}
	return encodeRecord(m, plan, validate)
}

func encodeRecord(m PGN, plan *codecPlan, validate bool) ([]byte, error) {
	source := reflect.ValueOf(m).Elem()
	writer := NewPGNDataStreamWriter()
	writer.canonical = !validate
	writer.compactText = m.MessageInfo().rawPayload != nil

	// Derived fields (group counts, binary length references) override any
	// user-set value; collect them before writing so a length field that
	// precedes its data field encodes the derived value.
	overrides, raws := plan.encodingValues(source, nil)

	steps := plan.steps
	alarm, isAlarm := m.(*SimnetAlarmMessage)
	compact := isAlarm && compactAlarmEncoding(alarm)
	if compact {
		steps = steps[:4]
	}
	for _, step := range steps {
		if step.group != nil {
			encodeGroup(writer, step.group, source, raws)
			continue
		}
		included, conditionErr := conditionSatisfied(step.field.condition, raws)
		if conditionErr != nil {
			writer.setErr(fmt.Errorf("field %d (%s): %w", step.field.order, step.field.name, conditionErr))
			continue
		}
		if !included {
			continue
		}
		encodeField(writer, step.field, source, overrides, raws)
	}
	if compact {
		if alarm.C != nil && *alarm.C == 0 {
			data, err := encodeUTF16LE(alarm.Text)
			if err != nil {
				writer.setErr(err)
			} else {
				writer.writeControlText(0, data)
			}
		} else {
			writer.writeSizedControlString(alarm.Text, 217)
		}
		if len(writer.Bytes()) > 223 {
			writer.setErr(errors.New("alarm text exceeds fast-packet capacity"))
		}
	}
	return writer.Bytes(), writer.Err()
}

// The pinned, incomplete alarm schema describes a fixed-width record. The
// capture also contains a compact STRING_LAU record. Recognize its exact
// extent and keep the schema layout for legacy fixed-width records.
func compactAlarmRecord(payload []byte) bool {
	return len(payload) >= 6 && len(payload) <= 223 && int(payload[4])+4 == len(payload) && payload[5] <= 1
}

func compactAlarmEncoding(alarm *SimnetAlarmMessage) bool {
	if wire := alarm.Info.rawPayload; len(wire) != 0 {
		return compactAlarmRecord(wire)
	}
	if alarm.B == nil {
		return alarm.C == nil || *alarm.C <= 1
	}
	// Replacing MessageInfo drops the retained wire. Legacy full-width
	// records remain distinguishable by their nominal text length.
	return alarm.C != nil && *alarm.C <= 1 && *alarm.B >= 2 && *alarm.B <= 219 && len(alarm.Text) < 223
}

// codecPlanForMessage resolves the compiled plan for a PGN message value.
func codecPlanForMessage(m PGN) (*codecPlan, error) {
	t := reflect.TypeOf(m)
	if t == nil || t.Kind() != reflect.Pointer || reflect.ValueOf(m).IsNil() || t.Elem().Kind() != reflect.Struct {
		return nil, fmt.Errorf("PGN message must be a struct pointer, got %T", m)
	}
	return codecPlanFor(t.Elem())
}

// codecPlanFor returns the cached plan for a PGN struct type, compiling it on
// first use.
func codecPlanFor(t reflect.Type) (*codecPlan, error) {
	if cached, ok := codecPlanCache.Load(t); ok {
		return cached.(*codecPlan), nil
	}
	plan, err := compileCodecPlan(t)
	if err != nil {
		return nil, err
	}
	codecPlanCache.Store(t, plan)
	return plan, nil
}

// compileCodecPlan builds the decode/encode program for a PGN struct type
// from its registered metadata and its `n2k` struct tags.
func compileCodecPlan(t reflect.Type) (*codecPlan, error) {
	info := structInfoLookup[t.Name()]
	if info == nil {
		return nil, fmt.Errorf("no PGN metadata registered for struct %s", t.Name())
	}
	sets := [2]repeatSpec{
		{start: info.RepeatingFieldSet1StartField, size: info.RepeatingFieldSet1Size, count: info.RepeatingFieldSet1CountField},
		{start: info.RepeatingFieldSet2StartField, size: info.RepeatingFieldSet2Size, count: info.RepeatingFieldSet2CountField},
	}
	if parent := info.RepeatingFieldSet2Parent; parent != nil {
		if *parent != 1 {
			return nil, fmt.Errorf("PGN struct %s has unknown repeating set parent %d", t.Name(), *parent)
		}
		sets[1].parent = *parent
	}
	steps, err := compileSteps(t, info, sortedFieldOrders(info.Fields), sets, 0)
	if err != nil {
		return nil, fmt.Errorf("PGN struct %s: %w", t.Name(), err)
	}
	return &codecPlan{info: info, recordPlan: planRecord(steps)}, nil
}

type repeatSpec struct {
	start, size, count *int
	parent             int // 0 for a message, 1 for a record of the first set
}

// compileSteps resolves field indexes against the struct that owns the fields.
// A group's orders are compiled once in its element scope and skipped in its parent.
func compileSteps(t reflect.Type, info *PgnInfo, orders []int, sets [2]repeatSpec, owner int) ([]planStep, error) {
	indexes, slices, err := codecStructIndexes(t)
	if err != nil {
		return nil, err
	}
	var steps []planStep
	lastDynLen := 0
	for i := 0; i < len(orders); {
		order := orders[i]
		var group *planGroup
		for g, spec := range sets {
			if spec.parent != owner || spec.start == nil || *spec.start != order || slices[g] < 0 {
				continue
			}
			if spec.size == nil || *spec.size <= 0 || *spec.size > len(orders)-i || orders[i+*spec.size-1] != order+*spec.size-1 {
				return nil, fmt.Errorf("invalid field range for repeating set %d", g+1)
			}
			slice := t.Field(slices[g]).Type
			if slice.Kind() != reflect.Slice || slice.Elem().Kind() != reflect.Struct {
				return nil, fmt.Errorf("repeating set %d must be a slice of structs", g+1)
			}
			end := i + *spec.size
			members, err := compileSteps(slice.Elem(), info, orders[i:end], sets, g+1)
			if err != nil {
				return nil, err
			}
			group = &planGroup{sliceIndex: slices[g], elemType: slice.Elem(), recordPlan: planRecord(members)}
			if spec.count != nil {
				group.countOrder = *spec.count
			}
			i = end
			break
		}
		if group != nil {
			steps = append(steps, planStep{group: group})
			continue
		}
		field, err := compileCodecField(info, order, indexes, &lastDynLen)
		if err != nil {
			return nil, err
		}
		if owner == 0 && i == len(orders)-1 && field.kind == fieldKindBinary && field.bitLength == 0 && field.refOrder == 0 && field.dynLenOrder == 0 {
			field.trailingBinary = true
		}
		steps = append(steps, planStep{field: field})
		i++
	}
	return steps, nil
}

// compileCodecField classifies one metadata field into a planField and
// resolves its struct field index. lastDynLen threads the order of the most
// recent DYNAMIC_FIELD_LENGTH field within the current section (fixed fields
// or one repeating group) so a following DYNAMIC_FIELD_VALUE can reference it.
func compileCodecField(info *PgnInfo, order int, indexByOrder map[int]int, lastDynLen *int) (*planField, error) {
	desc := info.Fields[order]
	condition, err := compileFieldCondition(desc.Condition)
	if err != nil {
		return nil, fmt.Errorf("field %d (%s): %w", order, desc.Name, err)
	}
	field := &planField{
		order:                    order,
		name:                     desc.Name,
		fieldIndex:               -1,
		bitLength:                desc.BitLength,
		signed:                   desc.Signed,
		encoding:                 desc.Encoding,
		trailingZeroIsDigitField: desc.TrailingZeroIsDigitField,
		trailingZeroIsDigitValue: desc.TrailingZeroIsDigitValue,
		condition:                condition,
		resolution:               float64(desc.Resolution),
		rangeMin:                 desc.RangeMin,
		rangeMax:                 desc.RangeMax,
		sentinels:                make(map[int64]struct{}, 3),
	}
	if desc.Encoding != "" && (desc.Encoding != "RDS_G0" || desc.SourceType != "STRING_LZ") {
		return nil, fmt.Errorf("field %d (%s): unsupported encoding %q for %s", order, desc.Name, desc.Encoding, desc.SourceType)
	}
	if field.resolution == 0 {
		field.resolution = 1
	}
	if desc.Offset != nil {
		field.offset = *desc.Offset
	}
	if field.signed && field.offset != 0 && field.bitLength >= 64 {
		return nil, fmt.Errorf("field %d (%s): offset wire ticks do not fit int64 storage", order, desc.Name)
	}
	unknown := pgnschema.UnknownValue(info.Id, order, desc.UnknownValue)
	for _, sentinel := range []*int64{desc.OutOfRangeValue, desc.ReservedValue, unknown} {
		if sentinel != nil {
			field.sentinels[*sentinel] = struct{}{}
		}
	}
	switch desc.SourceType {
	case "RESERVED":
		field.kind = fieldKindReserved
	case "SPARE":
		field.kind = fieldKindSpare
	case "ADDRESS":
		field.kind = fieldKindRawNumber
	case "STRING_FIX":
		field.kind = fieldKindFixedString
	case "STRING_LZ":
		field.kind = fieldKindLengthString
	case "STRING_LAU":
		field.kind = fieldKindControlString
	case "BINARY", "VARIABLE", "DYNAMIC_FIELD_VALUE":
		field.kind = fieldKindBinary
		field.commandedParameter = info.PGN == 126208 && desc.SourceType == "VARIABLE"
		if desc.BitLengthField != nil {
			field.refOrder = *desc.BitLengthField
			var ok bool
			field.refIndex, ok = indexByOrder[field.refOrder]
			if !ok {
				return nil, fmt.Errorf("field %d (%s): missing bit length field %d", order, desc.Name, field.refOrder)
			}
		} else if desc.SourceType == "DYNAMIC_FIELD_VALUE" && *lastDynLen != 0 {
			field.dynLenOrder = *lastDynLen
			field.dynLenOverhead = uint64(info.Fields[*lastDynLen].DynamicFieldLengthOverhead)
			*lastDynLen = 0
		}
	case "FLOAT":
		field.kind = fieldKindFloat
	case "DECIMAL":
		field.kind = fieldKindDecimal
		if desc.BitLength == 0 || desc.BitLength%8 != 0 {
			return nil, fmt.Errorf("field %d (%s): invalid decimal width %d", order, desc.Name, desc.BitLength)
		}
	default:
		switch {
		case desc.Match != nil:
			field.kind = fieldKindMatch
			field.match = desc.Match
		case desc.LookupEnumeration != "" || desc.LookupBitEnumeration != "" ||
			desc.LookupIndirectEnumeration != "" || desc.LookupFieldTypeEnumeration != "":
			field.kind = fieldKindLookup
		case unknown != nil:
			field.kind = fieldKindNullableNumber
		default:
			field.kind = fieldKindRawNumber
		}
	}
	if desc.SourceType == "DYNAMIC_FIELD_LENGTH" {
		*lastDynLen = order
	}
	if desc.GolangType != "" {
		index, ok := indexByOrder[order]
		if !ok {
			return nil, fmt.Errorf("no struct field tagged for metadata order %d (%s)", order, desc.Name)
		}
		field.fieldIndex = index
	}
	return field, nil
}

func compileFieldCondition(condition string) (fieldCondition, error) {
	switch condition {
	case "":
		return conditionAlways, nil
	case "PGNIsProprietary":
		return conditionPGNIsProprietary, nil
	default:
		return conditionAlways, fmt.Errorf("unsupported field condition %q", condition)
	}
}

// conditionSatisfied evaluates a compiled predicate using raw field values
// from the same message. PGNIsProprietary is defined by the commanded PGN in
// field order 2 of NMEA group-function messages.
func conditionSatisfied(condition fieldCondition, raws map[int]uint64) (bool, error) {
	switch condition {
	case conditionAlways:
		return true, nil
	case conditionPGNIsProprietary:
		commandedPGN, ok := raws[2]
		if !ok {
			// A zero-value group-function struct has no commanded PGN. Treat the
			// optional proprietary header as absent; callers still receive normal
			// validation if they populate an invalid PGN value.
			return false, nil
		}
		return IsProprietaryPGN(uint32(commandedPGN)), nil
	default:
		return false, fmt.Errorf("unsupported compiled field condition %d", condition)
	}
}

// codecStructIndexes reads the `n2k` struct tags of t, returning the field
// index for each numeric order tag and the indexes of the rep1/rep2 slice
// fields (-1 when absent).
func codecStructIndexes(t reflect.Type) (map[int]int, [2]int, error) {
	indexByOrder := make(map[int]int)
	sliceIndexes := [2]int{-1, -1}
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("n2k")
		if tag == "" {
			continue
		}
		switch tag {
		case "rep1":
			sliceIndexes[0] = i
		case "rep2":
			sliceIndexes[1] = i
		default:
			order, err := strconv.Atoi(tag)
			if err != nil {
				return nil, sliceIndexes, fmt.Errorf("field %s has invalid n2k tag %q", t.Field(i).Name, tag)
			}
			indexByOrder[order] = i
		}
	}
	return indexByOrder, sliceIndexes, nil
}

// sortedFieldOrders returns the metadata field orders in ascending order.
func sortedFieldOrders(fields map[int]*FieldDescriptor) []int {
	orders := make([]int, 0, len(fields))
	for order := range fields {
		orders = append(orders, order)
	}
	sort.Ints(orders)
	return orders
}

// decodeField decodes one field from the stream into target's struct field.
func decodeField(stream *PGNDataStream, field *planField, target reflect.Value, raws map[int]uint64) error {
	switch field.kind {
	case fieldKindReserved, fieldKindSpare:
		stream.skipBits(field.bitLength)
		return nil
	case fieldKindFixedString:
		value, err := stream.readFixedString(field.bitLength)
		if err != nil {
			return err
		}
		target.Field(field.fieldIndex).SetString(value)
	case fieldKindLengthString:
		value, err := stream.readStringWithLength()
		if err != nil {
			return err
		}
		if field.encoding == "RDS_G0" {
			value = decodeRDSText(value)
		}
		target.Field(field.fieldIndex).SetString(value)
	case fieldKindControlString:
		value, err := stream.readStringWithLengthAndControl()
		if err != nil {
			return err
		}
		target.Field(field.fieldIndex).SetString(value)
	case fieldKindFloat:
		value, err := stream.readFloat32()
		if err != nil {
			return err
		}
		setOptional(target.Field(field.fieldIndex), value)
	case fieldKindDecimal:
		value, err := readDecimal(stream, field.bitLength, field.keepDecimalZero(raws))
		if err != nil {
			return err
		}
		target.Field(field.fieldIndex).SetString(value)
	case fieldKindBinary:
		bits, err := binaryFieldBits(field, raws, stream)
		if err != nil {
			return err
		}
		value, err := stream.readBinaryData(bits)
		if err != nil {
			return err
		}
		target.Field(field.fieldIndex).SetBytes(value)
	case fieldKindMatch, fieldKindLookup, fieldKindRawNumber, fieldKindNullableNumber:
		raw, err := stream.getNumberRaw(field.bitLength)
		if err != nil {
			return err
		}
		// Test the raw sentinel before allocating the final typed pointer.
		dest := target.Field(field.fieldIndex)
		if field.kind == fieldKindNullableNumber && raw == field.nullValue() {
			dest.SetZero()
			return nil
		}
		if raws != nil {
			raws[field.order] = raw
		}
		setRawNumber(dest, raw, field)
	}
	return nil
}

// decodeGroup decodes one repeating field set into its slice field. The
// returned done flag reports that the payload is exhausted (or ended inside a
// group, whose partial element is discarded) and decoding should stop.
//
// Only a genuine end-of-payload discards a partial final element. Unsupported
// dynamic widths stop the decode with an explicit partial-result issue; other
// malformed fields fail the decode.
func decodeGroup(stream *PGNDataStream, group *planGroup, target reflect.Value, raws map[int]uint64) (bool, error) {
	count := -1
	if group.countOrder != 0 {
		if raw, ok := raws[group.countOrder]; ok {
			count = int(raw)
		}
	}
	sliceField := target.Field(group.sliceIndex)
	slice := reflect.MakeSlice(sliceField.Type(), 0, 0)
	for i := 0; count < 0 || i < count; i++ {
		if stream.isEOF() {
			break
		}
		element := reflect.New(group.elemType).Elem()
		var elementRaws map[int]uint64
		if group.needsRaw {
			elementRaws = maps.Clone(raws)
		} else if group.needsOverrides {
			elementRaws = make(map[int]uint64)
		}
		start := stream.getBitOffset()
		done := false
		for j, step := range group.steps {
			if step.group != nil {
				var err error
				done, err = decodeGroup(stream, step.group, element, elementRaws)
				if err != nil {
					setGroupSlice(sliceField, slice)
					return false, err
				}
				if done && j+1 < len(group.steps) {
					setGroupSlice(sliceField, slice)
					return true, nil
				}
				continue
			}
			field := step.field
			included, err := conditionSatisfied(field.condition, elementRaws)
			if err != nil {
				return false, fmt.Errorf("repeating group field %d (%s): %w", field.order, field.name, err)
			}
			if !included {
				continue
			}
			// At EOF an explicitly empty dynamic value still completes its record.
			if length, known := elementRaws[field.dynLenOrder]; stream.isEOF() && (!known || length > field.dynLenOverhead) {
				setGroupSlice(sliceField, slice)
				return true, nil
			}
			if err := decodeField(stream, field, element, elementRaws); err != nil {
				setGroupSlice(sliceField, slice)
				if errors.Is(err, ErrUnexpectedPayloadEnd) {
					return true, nil
				}
				return false, fmt.Errorf("decode repeating group field %d: %w", field.order, err)
			}
		}
		if stream.getBitOffset() == start {
			return false, fmt.Errorf("repeating set %s consumed no data", group.elemType.Name())
		}
		slice = reflect.Append(slice, element)
		if done {
			setGroupSlice(sliceField, slice)
			return true, nil
		}
	}
	setGroupSlice(sliceField, slice)
	return stream.isEOF(), nil
}

// binaryFieldBits resolves the width of a binary field at decode time.
// Variable widths are clamped to the remaining payload, mirroring upstream
// decoder behavior for truncated or sentinel-valued length fields.
func binaryFieldBits(field *planField, raws map[int]uint64, stream *PGNDataStream) (uint16, error) {
	if field.commandedParameter {
		return commandedParameterBits(raws, field.order)
	}
	if field.refOrder == 0 && field.dynLenOrder == 0 && !field.trailingBinary {
		return field.bitLength, nil
	}
	remaining := uint64(0)
	if total := uint32(len(stream.data)) * 8; total > stream.getBitOffset() {
		remaining = uint64(total - stream.getBitOffset())
	}
	bits := remaining
	if field.refOrder != 0 {
		if raw, ok := raws[field.refOrder]; ok {
			// The referenced field carries the width in bits.
			bits = raw
		}
	} else if raw, ok := raws[field.dynLenOrder]; ok {
		if raw < field.dynLenOverhead {
			return 0, fmt.Errorf("record length %d is smaller than the %d-byte header", raw, field.dynLenOverhead)
		}
		bits = (raw - field.dynLenOverhead) * 8
	}
	if bits > remaining {
		bits = remaining
	}
	return uint16(bits), nil
}

func commandedParameterBits(raws map[int]uint64, order int) (uint16, error) {
	commanded, hasPGN := raws[2]
	parameter, hasParameter := raws[order-1]
	if !hasPGN || !hasParameter || commanded > 0x3ffff || parameter > 255 {
		return 0, fmt.Errorf("%w at field %d: missing commanded PGN or parameter", ErrUnsupportedField, order)
	}
	var width uint16
	for _, info := range PgnInfoLookup[uint32(commanded)] {
		field := info.Fields[int(parameter)]
		if info.Fallback || field == nil || field.BitLengthVariable || field.BitLength == 0 || field.Condition != "" {
			return 0, fmt.Errorf("%w at field %d: PGN %d parameter %d has no fixed width", ErrUnsupportedField, order, commanded, parameter)
		}
		// Group-function parameter values occupy whole bytes even when their
		// source field is a sub-byte value in the commanded PGN.
		candidate := ((field.BitLength + 7) / 8) * 8
		if width != 0 && width != candidate {
			return 0, fmt.Errorf("%w at field %d: PGN %d parameter %d has ambiguous width", ErrUnsupportedField, order, commanded, parameter)
		}
		width = candidate
	}
	if width == 0 {
		return 0, fmt.Errorf("%w at field %d: unknown PGN %d parameter %d", ErrUnsupportedField, order, commanded, parameter)
	}
	return width, nil
}

// setOptional stores a typed pointer (or nil) into a pointer-typed struct field.
func setOptional[T any](field reflect.Value, value *T) {
	if value == nil {
		field.Set(reflect.Zero(field.Type()))
		return
	}
	field.Set(reflect.ValueOf(value))
}

// setRawNumber stores a raw numeric value into a *uint64 or *int64 struct
// field, sign-extending two's-complement fields. Offset-encoded fields keep
// unsigned wire ticks even when the physical range and Go storage are signed.
func setRawNumber(field reflect.Value, raw uint64, planned *planField) {
	if planned.signed {
		value := int64(raw)
		if planned.twosComplement() {
			value = signExtend(raw, planned.bitLength)
		}
		field.Set(reflect.ValueOf(&value))
		return
	}
	value := raw
	field.Set(reflect.ValueOf(&value))
}

// setGroupSlice stores a decoded group slice, leaving the field nil when no
// complete element was decoded.
func setGroupSlice(field reflect.Value, slice reflect.Value) {
	if slice.Len() == 0 {
		field.Set(reflect.Zero(field.Type()))
		return
	}
	field.Set(slice)
}

// encodeField writes one field from source's struct field to the writer.
// overrides carries derived values (group counts, binary lengths) keyed by
// field order that take precedence over the struct field value.
func encodeField(writer *PGNDataStreamWriter, field *planField, source reflect.Value, overrides, raws map[int]uint64) {
	switch field.kind {
	case fieldKindReserved:
		writer.writeReservedBits(field.bitLength)
	case fieldKindSpare:
		writer.writeSpareBits(field.bitLength)
	case fieldKindFixedString:
		writer.writeFixedString(source.Field(field.fieldIndex).String(), field.bitLength)
	case fieldKindLengthString:
		value := source.Field(field.fieldIndex).String()
		if field.encoding == "RDS_G0" {
			var err error
			value, err = encodeRDSText(value)
			if err != nil {
				writer.setErr(err)
				return
			}
		}
		writer.writeStringWithLength(value)
	case fieldKindControlString:
		writer.writeStringWithLengthAndControl(source.Field(field.fieldIndex).String())
	case fieldKindFloat:
		value, _ := source.Field(field.fieldIndex).Interface().(*float32)
		writer.writeFloat32(value)
	case fieldKindDecimal:
		writeDecimal(writer, source.Field(field.fieldIndex).String(), field.bitLength, field.keepDecimalZero(raws))
	case fieldKindBinary:
		data := source.Field(field.fieldIndex).Bytes()
		bits := field.bitLength
		if len(data) > maxPayloadBytes {
			writer.setErr(errPayloadTooLarge)
			return
		}
		if field.refOrder != 0 {
			bits = uint16(overrides[field.refOrder])
		} else if field.dynLenOrder != 0 || bits == 0 {
			bits = uint16(len(data) * 8)
		}
		writer.writeBinaryData(data, bits)
	case fieldKindMatch, fieldKindLookup, fieldKindNullableNumber, fieldKindRawNumber:
		encodeNumericField(writer, field, source, overrides)
	}
}

// encodeNumericField writes a numeric field, applying derived overrides,
// null sentinels for nil values, and Match values for nil match fields.
func encodeNumericField(writer *PGNDataStreamWriter, field *planField, source reflect.Value, overrides map[int]uint64) {
	if raw, ok := overrides[field.order]; ok {
		if writer.canonical {
			// A captured sentinel may leave more bytes than its length field
			// can represent. Private comparisons must retain the entire derived
			// length, including bit counts up to maxPayloadBytes * 8.
			writer.setErr(writer.putNumberRaw(raw, max(field.bitLength, 16)))
			return
		}
		// Real counts and lengths cannot use sentinel codes.
		if _, sentinel := field.sentinels[int64(raw)]; sentinel {
			writer.setErr(fmt.Errorf("field %d (%s): derived value %d is a sentinel", field.order, field.name, raw))
			return
		}
		if err := field.validateUnsigned(raw); err != nil {
			writer.setErr(err)
			return
		}
		writer.setErr(writer.putNumberRaw(raw, field.bitLength))
		return
	}
	if field.signed {
		value, _ := source.Field(field.fieldIndex).Interface().(*int64)
		if value != nil {
			if !writer.canonical {
				if err := field.validateSigned(*value); err != nil {
					writer.setErr(err)
					return
				}
			}
			if field.twosComplement() {
				writer.writeInt64(value, field.bitLength)
			} else {
				writer.setErr(writer.putNumberRaw(uint64(*value), field.bitLength))
			}
			return
		}
		if field.match != nil {
			writer.writeLookupField(uint64(*field.match), field.bitLength)
			return
		}
		if field.twosComplement() {
			writer.setErr(writer.putNullSigned(field.bitLength))
		} else {
			writer.setErr(writer.putNullUnsigned(field.bitLength))
		}
		return
	}
	value, _ := source.Field(field.fieldIndex).Interface().(*uint64)
	if value != nil {
		if !writer.canonical {
			if err := field.validateUnsigned(*value); err != nil {
				writer.setErr(err)
				return
			}
		}
		writer.writeUInt64(value, field.bitLength)
		return
	}
	if field.match != nil {
		writer.writeLookupField(uint64(*field.match), field.bitLength)
		return
	}
	writer.setErr(writer.putNullUnsigned(field.bitLength))
}

// encodeGroup writes every element of a repeating field set. Length
// references inside a group always point at fields of the same group, so
// derived overrides are computed per element.
func encodeGroup(writer *PGNDataStreamWriter, group *planGroup, source reflect.Value, parentRaws map[int]uint64) {
	slice := source.Field(group.sliceIndex)
	for i := 0; i < slice.Len() && writer.Err() == nil; i++ {
		element := slice.Index(i)
		overrides, raws := group.encodingValues(element, parentRaws)
		for _, step := range group.steps {
			if step.group != nil {
				encodeGroup(writer, step.group, element, raws)
				continue
			}
			field := step.field
			included, err := conditionSatisfied(field.condition, raws)
			if err != nil {
				writer.setErr(fmt.Errorf("repeating group field %d (%s): %w", field.order, field.name, err))
				continue
			}
			if !included {
				continue
			}
			if field.commandedParameter && !writer.canonical {
				bits, err := commandedParameterBits(raws, field.order)
				if err != nil {
					writer.setErr(err)
					continue
				}
				if size := element.Field(field.fieldIndex).Len(); size != int(bits/8) {
					writer.setErr(fmt.Errorf("field %d (%s): parameter value has %d bytes, want %d", field.order, field.name, size, bits/8))
					continue
				}
			}
			encodeField(writer, field, element, overrides, raws)
		}
	}
}

// encodingValues derives counts and lengths from the slices in this record.
// Each invocation has its own overrides so sibling tables can have different counts.
func (plan recordPlan) encodingValues(source reflect.Value, parent map[int]uint64) (map[int]uint64, map[int]uint64) {
	var overrides map[int]uint64
	if plan.needsOverrides {
		overrides = make(map[int]uint64)
		for _, step := range plan.steps {
			if group := step.group; group != nil {
				if group.countOrder != 0 {
					overrides[group.countOrder] = uint64(source.Field(group.sliceIndex).Len())
				}
				continue
			}
			addLengthOverride(overrides, step.field, source)
		}
	}
	if !plan.needsRaw {
		return overrides, nil
	}
	raws := make(map[int]uint64, len(parent)+len(plan.steps))
	maps.Copy(raws, parent)
	for _, step := range plan.steps {
		if step.field != nil {
			collectFieldRaw(raws, step.field, source, overrides)
		}
	}
	return overrides, raws
}

func collectFieldRaw(raws map[int]uint64, field *planField, source reflect.Value, overrides map[int]uint64) {
	if raw, ok := overrides[field.order]; ok {
		raws[field.order] = raw
		return
	}
	if field.fieldIndex < 0 {
		return
	}
	value := source.Field(field.fieldIndex)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		if field.match != nil {
			raws[field.order] = uint64(*field.match)
		}
		return
	}
	switch v := value.Elem(); v.Kind() {
	case reflect.Uint64:
		raws[field.order] = v.Uint()
	case reflect.Int64:
		raws[field.order] = uint64(v.Int())
	}
}

// Offset-encoded signed quantities use unsigned excess-K wire values;
// only signed fields without an offset use two's-complement representation.
func (field *planField) twosComplement() bool {
	return field.signed && field.offset == 0
}

func (field *planField) nullValue() uint64 {
	bits := field.bitLength
	if field.twosComplement() {
		bits--
	}
	return ^uint64(0) >> (64 - bits)
}

func (field *planField) validateSigned(value int64) error {
	if field.match != nil && value != int64(*field.match) {
		return fmt.Errorf("field %d (%s): value %d must match selector %d", field.order, field.name, value, *field.match)
	}
	if !field.twosComplement() {
		if value < 0 {
			return fmt.Errorf("field %d (%s): negative offset wire value %d", field.order, field.name, value)
		}
		return field.validateUnsigned(uint64(value))
	}
	if field.bitLength == 0 || field.bitLength > 64 {
		return fmt.Errorf("field %d (%s): invalid signed width %d", field.order, field.name, field.bitLength)
	}
	if field.bitLength < 64 {
		minValue := -(int64(1) << (field.bitLength - 1))
		maxValue := (int64(1) << (field.bitLength - 1)) - 1
		if value < minValue || value > maxValue {
			return fmt.Errorf("field %d (%s): value %d exceeds %d-bit signed range [%d,%d]", field.order, field.name, value, field.bitLength, minValue, maxValue)
		}
		_, declaredSentinel := field.sentinels[value]
		if field.kind == fieldKindNullableNumber && value == maxValue && !declaredSentinel {
			return fmt.Errorf("field %d (%s): value %d is the null sentinel; use nil", field.order, field.name, value)
		}
	}
	return field.validatePhysical(float64(value)*field.resolution+field.offset, value)
}

func (field *planField) validateUnsigned(value uint64) error {
	if field.match != nil && value != uint64(*field.match) {
		return fmt.Errorf("field %d (%s): value %d must match selector %d", field.order, field.name, value, *field.match)
	}
	if field.bitLength == 0 || field.bitLength > 64 {
		return fmt.Errorf("field %d (%s): invalid unsigned width %d", field.order, field.name, field.bitLength)
	}
	if field.bitLength < 64 {
		maxValue := uint64(1)<<field.bitLength - 1
		if value > maxValue {
			return fmt.Errorf("field %d (%s): value %d exceeds %d-bit unsigned range [0,%d]", field.order, field.name, value, field.bitLength, maxValue)
		}
		_, declaredSentinel := field.sentinels[int64(value)]
		if field.kind == fieldKindNullableNumber && value == maxValue && !declaredSentinel {
			return fmt.Errorf("field %d (%s): value %d is the null sentinel; use nil", field.order, field.name, value)
		}
	}
	if value > math.MaxInt64 {
		return field.validatePhysical(float64(value)*field.resolution+field.offset, 0)
	}
	return field.validatePhysical(float64(value)*field.resolution+field.offset, int64(value))
}

func (field *planField) validatePhysical(value float64, raw int64) error {
	if field.kind != fieldKindNullableNumber && field.kind != fieldKindRawNumber {
		return nil
	}
	if _, ok := field.sentinels[raw]; ok {
		return nil
	}
	if field.rangeMin != nil && value < *field.rangeMin && !approximatelyEqual(value, *field.rangeMin) {
		return fmt.Errorf("field %d (%s): physical value %g is below minimum %g", field.order, field.name, value, *field.rangeMin)
	}
	if field.rangeMax != nil && value > *field.rangeMax && !approximatelyEqual(value, *field.rangeMax) {
		return fmt.Errorf("field %d (%s): physical value %g exceeds maximum %g", field.order, field.name, value, *field.rangeMax)
	}
	return nil
}

func approximatelyEqual(left, right float64) bool {
	scale := math.Max(1, math.Max(math.Abs(left), math.Abs(right)))
	return math.Abs(left-right) <= scale*1e-12
}

// addLengthOverride records the derived value of a binary field's length
// reference: bit count for BitLengthField references, byte count for
// DYNAMIC_FIELD_LENGTH references.
func addLengthOverride(overrides map[int]uint64, field *planField, source reflect.Value) {
	if field.kind != fieldKindBinary {
		return
	}
	length := uint64(source.Field(field.fieldIndex).Len())
	if field.refOrder != 0 {
		bits := length * 8
		if count := source.Field(field.refIndex); !count.IsNil() {
			declared := count.Elem().Uint()
			if declared <= bits && bits-declared < 8 {
				bits = declared
			}
		}
		overrides[field.refOrder] = bits
	} else if field.dynLenOrder != 0 {
		overrides[field.dynLenOrder] = length + field.dynLenOverhead
	}
}
