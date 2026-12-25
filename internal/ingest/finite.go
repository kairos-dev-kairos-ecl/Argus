package ingest

import (
	"math"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// dropNonFinite removes the numbers from a message that are NaN or infinite, which
// JSON cannot hold and which spoil every average they are part of. The field is then
// not set, or 0 if it cannot be unset, and in lists 0, so that the others keep
// their places.
//
// It returns how many it removed. The rest of the signal stays. Refusing the signal
// would let whoever can cause one such number, for example in a score, keep the signal
// from being recorded.
func dropNonFinite(m protoreflect.Message) (dropped int) {
	m.Range(func(field protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		value := field
		if field.IsMap() {
			value = field.MapValue()
		}
		number := value.Kind() == protoreflect.FloatKind || value.Kind() == protoreflect.DoubleKind
		if !number && value.Message() == nil {
			return true
		}
		zero := protoreflect.ValueOfFloat64(0)
		if value.Kind() == protoreflect.FloatKind {
			zero = protoreflect.ValueOfFloat32(0)
		}
		switch {
		case field.IsList():
			list := v.List()
			for i := range list.Len() {
				if !number {
					dropped += dropNonFinite(list.Get(i).Message())
				} else if !isFinite(list.Get(i).Float()) {
					list.Set(i, zero)
					dropped++
				}
			}
		case field.IsMap():
			v.Map().Range(func(k protoreflect.MapKey, element protoreflect.Value) bool {
				if !number {
					dropped += dropNonFinite(element.Message())
				} else if !isFinite(element.Float()) {
					v.Map().Set(k, zero)
					dropped++
				}
				return true
			})
		case !number:
			dropped += dropNonFinite(v.Message())
		case !isFinite(v.Float()):
			m.Clear(field)
			dropped++
		}
		return true
	})
	return dropped
}

func isFinite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }
