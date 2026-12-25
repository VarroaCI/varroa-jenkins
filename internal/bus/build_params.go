package bus

// MaskedParamValue replaces the value of a sensitive parameter in a build
// event. The gateway writes it, and the record store keeps it as the value.
// No reader can get the real value back.
const MaskedParamValue = "<masked>"
