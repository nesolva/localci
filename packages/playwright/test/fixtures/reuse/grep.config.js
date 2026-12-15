const { defineConfig } = require("@playwright/test");
const { withLocalci } = require("../../../dist/config.js");

module.exports = withLocalci(
  defineConfig({
    testDir: "tests",
    workers: 1,
    projects: [{ name: "all" }, { name: "smoke", grep: /@smoke/, grepInvert: /@slow/ }],
  }),
);
