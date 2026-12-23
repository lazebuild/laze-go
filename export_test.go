package laze

// Kinds holds the kind constants, in order, for TestKinds.
var Kinds = []uint8{kindBool, kindS8, kindU8, kindS16, kindU16, kindS32, kindU32, kindS64, kindU64, kindF32,
	kindF64, kindChar, kindString, kindList, kindRecord, kindTuple, kindVariant, kindEnum, kindOption, kindResult,
	kindMap, kindFlags, kindBox, kindRule}
