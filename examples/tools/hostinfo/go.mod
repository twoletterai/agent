module github.com/twoletterai/agent/examples/tools/hostinfo

go 1.26.0

require github.com/twoletterai/agent/src v0.0.0

// Builds against the agent source in this repository. A tool package kept
// in its own repository would require a released version instead.
replace github.com/twoletterai/agent/src => ../../../src
