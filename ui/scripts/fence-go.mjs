// Some npm packages ship Go source files. A go.mod at the root of node_modules makes it a
// separate Go module, so the repository's `go ... ./...` commands don't build or vet them.
import { writeFileSync } from "node:fs";

writeFileSync(new URL("../node_modules/go.mod", import.meta.url), "module nexusstack.invalid/ui/node_modules\n");
