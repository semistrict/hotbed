/* tslint:disable */
/* eslint-disable */

/**
 * Reads recorded usage from a cell's collector lease (`<C>gc/lease`), returning JSON
 * [`CellUsageResult`].
 */
export function cellUsage(bridge: R2Bridge, cell_id: string): Promise<string>;

/**
 * Runs one GC pass over a single cell, returning JSON [`CollectResult`].
 */
export function collectCell(bridge: R2Bridge, cell_id: string, lease_ms: number, sweep_since_ms: number | null | undefined, shredded_json: string, holder_str: string): Promise<string>;

/**
 * Runs a read-only dry-run GC pass over one cell, returning JSON [`DryRunResult`].
 */
export function dryRunCell(bridge: R2Bridge, cell_id: string, shredded_json: string): Promise<string>;

/**
 * Lists all cells in the bucket, returning a JSON array of [`CellEntry`].
 */
export function listCells(bridge: R2Bridge): Promise<string>;

/**
 * Checks whether a cell is live by reading its head, returning JSON [`LiveCellResult`].
 */
export function liveCell(bridge: R2Bridge, cell_id: string): Promise<string>;

/**
 * Reads the durable shredded-tenant set from `events`, returning a JSON array of base32
 * tenant IDs.
 */
export function readShreddedTenants(bridge: R2Bridge): Promise<string>;

export type InitInput = RequestInfo | URL | Response | BufferSource | WebAssembly.Module;

export interface InitOutput {
    readonly memory: WebAssembly.Memory;
    readonly cellUsage: (a: any, b: number, c: number) => any;
    readonly collectCell: (a: any, b: number, c: number, d: number, e: number, f: number, g: number, h: number, i: number, j: number) => any;
    readonly dryRunCell: (a: any, b: number, c: number, d: number, e: number) => any;
    readonly listCells: (a: any) => any;
    readonly liveCell: (a: any, b: number, c: number) => any;
    readonly readShreddedTenants: (a: any) => any;
    readonly wasm_bindgen_b82812760c7188a4___convert__closures_____invoke___js_sys_51a156004fb5a52d___Function_fn_wasm_bindgen_b82812760c7188a4___JsValue_____wasm_bindgen_b82812760c7188a4___sys__Undefined___js_sys_51a156004fb5a52d___Function_fn_wasm_bindgen_b82812760c7188a4___JsValue_____wasm_bindgen_b82812760c7188a4___sys__Undefined_______true_: (a: number, b: number, c: any, d: any) => void;
    readonly wasm_bindgen_b82812760c7188a4___convert__closures_____invoke___wasm_bindgen_b82812760c7188a4___JsValue__core_37adf5fa73ae8b92___result__Result_____wasm_bindgen_b82812760c7188a4___JsError___true_: (a: number, b: number, c: any) => [number, number];
    readonly __wbindgen_malloc: (a: number, b: number) => number;
    readonly __wbindgen_realloc: (a: number, b: number, c: number, d: number) => number;
    readonly __wbindgen_free: (a: number, b: number, c: number) => void;
    readonly __wbindgen_exn_store: (a: number) => void;
    readonly __externref_table_alloc: () => number;
    readonly __wbindgen_externrefs: WebAssembly.Table;
    readonly __wbindgen_destroy_closure: (a: number, b: number) => void;
    readonly __externref_table_dealloc: (a: number) => void;
    readonly __wbindgen_start: () => void;
}

export type SyncInitInput = BufferSource | WebAssembly.Module;

/**
 * Instantiates the given `module`, which can either be bytes or
 * a precompiled `WebAssembly.Module`.
 *
 * @param {{ module: SyncInitInput }} module - Passing `SyncInitInput` directly is deprecated.
 *
 * @returns {InitOutput}
 */
export function initSync(module: { module: SyncInitInput } | SyncInitInput): InitOutput;

/**
 * If `module_or_path` is {RequestInfo} or {URL}, makes a request and
 * for everything else, calls `WebAssembly.instantiate` directly.
 *
 * @param {{ module_or_path: InitInput | Promise<InitInput> }} module_or_path - Passing `InitInput` directly is deprecated.
 *
 * @returns {Promise<InitOutput>}
 */
export default function __wbg_init (module_or_path?: { module_or_path: InitInput | Promise<InitInput> } | InitInput | Promise<InitInput>): Promise<InitOutput>;
