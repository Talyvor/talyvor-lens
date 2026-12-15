/**
 * LensClient — drop-in OpenAI client wrapper.
 *
 * Constructs the right headers once at init and hands them to a lazily-
 * instantiated OpenAI client. The OpenAI library is loaded via require()
 * inside ``openai()`` so a TypeScript build doesn't pull the type
 * dependency into the build graph when the consumer hasn't installed it.
 */

import { AgentWallet } from "./agentWallet";
import { Agents } from "./agents";
import { injectLensHeaders } from "./middleware";
import { HEADER_BRANCH, HEADER_PR } from "./types";

export interface LensClientOptions {
  lensUrl: string;
  apiKey: string;
  workspaceId?: string;
  team?: string;
  feature?: string;
  sessionId?: string;
  agentName?: string;
  branch?: string;
}

export class LensClient {
  public readonly lensUrl: string;
  private readonly apiKey: string;
  private readonly headers: Record<string, string>;

  constructor(options: LensClientOptions) {
    if (!options.lensUrl) {
      throw new Error("lensUrl is required");
    }
    if (!options.apiKey) {
      throw new Error("apiKey is required");
    }
    this.lensUrl = options.lensUrl.replace(/\/$/, "");
    this.apiKey = options.apiKey;
    this.headers = injectLensHeaders(
      {},
      {
        apiKey: options.apiKey,
        workspaceId: options.workspaceId || "default",
        team: options.team,
        feature: options.feature,
        sessionId: options.sessionId,
        agentName: options.agentName,
        branch: options.branch,
      },
    );
  }

  /**
   * Returns an OpenAI client configured to talk to Lens.
   *
   * Usage:
   *   const ai = client.openai();
   *   const r = await ai.chat.completions.create({ ... });
   */
  openai(): unknown {
    // eslint-disable-next-line @typescript-eslint/no-var-requires
    const mod = require("openai");
    const OpenAI = mod.OpenAI ?? mod.default ?? mod;
    const ai = new OpenAI({
      baseURL: `${this.lensUrl}/v1/proxy/openai/v1`,
      apiKey: this.apiKey,
      defaultHeaders: this.headers,
    });
    // B17.321: the client resends a call whose answer it never got, and out of the box with no key, so
    // Lens charged the retry as a second call. With this header every call gets a key of its own that
    // its retries repeat, and Lens charges the call once (B19.2).
    ai.idempotencyHeader = "Idempotency-Key";
    return ai;
  }

  /**
   * The agent's wallet: balance, requestApproval, pay and receipt. For a key
   * attached to an agent — the calls act on that agent's own account,
   * within its spending rules, and Lens logs every one.
   */
  get wallet(): AgentWallet {
    return new AgentWallet(this.lensUrl, this.headers);
  }

  /**
   * The workspace owner's side of Agent Wallets: create an agent, fund it,
   * issue its key, read its statement. For the owner's key, in this
   * client's workspace.
   */
  get agents(): Agents {
    return new Agents(this.lensUrl, this.headers["X-Talyvor-Workspace"], this.headers);
  }

  /** Return a copy of the headers Lens will add to every request. */
  getHeaders(): Record<string, string> {
    return { ...this.headers };
  }

  /**
   * Return a new client with session attribution overridden. Original
   * workspace, team, feature, branch, etc. headers are preserved.
   */
  withSession(sessionId: string, agentName?: string): LensClient {
    return this.derive({ sessionId, agentName });
  }

  /**
   * Return a new client with Git attribution headers set. PR number is
   * optional but commonly set on CI runs.
   */
  withBranch(branch: string, prNumber?: string): LensClient {
    const clone = this.derive({ branch });
    if (prNumber) {
      clone.headers[HEADER_PR] = prNumber;
    }
    return clone;
  }

  /**
   * Construct a new LensClient inheriting state. Internal so callers
   * use the semantic ``with*`` methods.
   */
  private derive(overrides: Partial<LensClientOptions>): LensClient {
    const clone = new LensClient({
      lensUrl: this.lensUrl,
      apiKey: this.apiKey,
      workspaceId: this.headers["X-Talyvor-Workspace"],
      team: this.headers["X-Talyvor-Team"],
      feature: this.headers["X-Talyvor-Feature"],
      sessionId: this.headers["X-Talyvor-Session"],
      agentName: this.headers["X-Talyvor-Agent"],
      branch: this.headers[HEADER_BRANCH],
      ...overrides,
    });
    // ⚠ AND CARRY ANY HEADER THE CONSTRUCTOR DOES NOT REBUILD. LensClientOptions has no
    // `prNumber`, so `withBranch(b, pr)` followed by `withSession(...)` DROPPED X-Talyvor-PR —
    // the documented usage (branch once per CI run, session per turn), silently, leaving the
    // proxy to store an attribution row with an empty pr_number that summaryByPRSQL predicates
    // on. Filling only the GAPS means a real override still wins. The Python SDK had the
    // identical defect in the identical place.
    for (const [name, value] of Object.entries(this.headers)) {
      if (clone.headers[name] === undefined) {
        clone.headers[name] = value;
      }
    }
    return clone;
  }
}
