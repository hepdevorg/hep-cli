package capture

import (
	_ "embed" // the scripts below.
)

//go:embed point/describe.js
var describeScript string

//go:embed point/parts.js
var partsBody string

//go:embed point/helper.js
var helperBody string

// partsScript answers what is where on the page, as JSON.
var partsScript = "(() => {\n" + describeScript + partsBody + "})()"

// MockupHelper is the script an interactive mockup gets so a person can
// point at it in the review (MockupHelperFile, before its own scripts).
var MockupHelper = []byte("(() => {\n" + describeScript + helperBody + "})();\n")

// MockupHelperFile is MockupHelper's file at the mockup's root.
const MockupHelperFile = "hep-point.js"
