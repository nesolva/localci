// One default config that picks the real one from $REUSE_CONFIG, so a shard runs without `-c`. When the listing
// child loads it ($LOCALCI_LISTING set), it leaves a line in $REUSE_COUNT.
const fs = require("node:fs");

if (process.env.LOCALCI_LISTING && process.env.REUSE_COUNT) fs.appendFileSync(process.env.REUSE_COUNT, "listed\n");
module.exports = require(`./${process.env.REUSE_CONFIG || "base"}.config.js`);
