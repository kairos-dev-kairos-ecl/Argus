/**
 * Express middleware for automatic instrumentation
 */

import { ArgusClient } from './client';
import { Layer, Severity } from './types';

// The parts of Express that are used here, so that the SDK does not need its types
interface Request {
  path: string;
  method: string;
  headers: { [name: string]: string | string[] | undefined };
  body?: any;
}
interface Response {
  statusCode: number;
  send: (data?: any) => any;
}
type NextFunction = (error?: any) => void;

function traceIdOf(req: Request): string | undefined {
  const value = req.headers['x-trace-id'];
  return (Array.isArray(value) ? value[0] : value) || undefined;
}

/** Never throws and never rejects. */
function emit(client: ArgusClient, ...args: Parameters<ArgusClient['emitSignal']>): void {
  client.emitSignal(...args).catch((error) => console.error(`Failed to emit signal: ${error?.name}`));
}

function errorText(error: unknown): string {
  try {
    return String(error);
  } catch {
    return 'error';
  }
}

function bodyText(body: unknown): string | undefined {
  try {
    return (typeof body === 'string' ? body : JSON.stringify(body)).substring(0, 1000);
  } catch {
    return undefined; // such as an object that contains itself
  }
}

export interface ArgusMiddlewareOptions {
  client?: ArgusClient | null;
  layer?: Layer;
  category?: string;
  severity?: Severity;
  excludePaths?: string[];
  /** Bodies are sent for layer L10 only: the context of the others has no field for them */
  includeRequestBody?: boolean;
  includeResponseBody?: boolean;
}

/**
 * Express middleware for automatic signal emission
 */
export function argusMiddleware(options: ArgusMiddlewareOptions = {}) {
  const {
    client = null,
    layer = Layer.L9_API_GATEWAY,
    category = 'http.request',
    severity = Severity.INFO,
    excludePaths = ['/health', '/metrics'],
    includeRequestBody = false,
    includeResponseBody = false,
  } = options;

  return (req: Request, res: Response, next: NextFunction) => {
    // Skip excluded paths
    if (excludePaths.some((path) => req.path === path || req.path.startsWith(path + '/'))) {
      return next();
    }

    const startTime = Date.now();
    const traceId = traceIdOf(req);

    // Wrap response.send to capture response
    const originalSend = res.send.bind(res);
    let emitted = false; // send() calls itself for objects
    res.send = function (data: any) {
      const durationMs = Date.now() - startTime;

      // Emit signal if client available (fail-open)
      if (client && !emitted) {
        emitted = true;
        const context: any = {
          method: req.method,
          path: req.path,
          status_code: res.statusCode,
        };

        if (includeRequestBody && req.body) {
          context.request_body = bodyText(req.body);
        }

        if (includeResponseBody && data) {
          context.response_body = bodyText(data);
        }

        emit(client, layer, category, severity, context, durationMs, traceId);
      }

      return originalSend(data);
    };

    next();
  };
}

/**
 * Decorator for automatic signal emission on Express route handlers
 */
export function observeRoute(
  layer: Layer = Layer.L9_API_GATEWAY,
  category: string = 'http.request',
  client: ArgusClient | null = null,
) {
  return (target: any, propertyKey: string, descriptor: PropertyDescriptor) => {
    const originalMethod = descriptor.value;

    descriptor.value = async function (req: Request, res: Response, next: NextFunction) {
      const startTime = Date.now();
      const traceId = traceIdOf(req);

      let result;
      try {
        result = await originalMethod.call(this, req, res, next);
      } catch (error) {
        if (client) {
          const context = { error: errorText(error), status_code: res.statusCode || 500 };
          emit(client, layer, category, Severity.HIGH, context, Date.now() - startTime, traceId);
        }
        throw error;
      }
      if (client) {
        emit(client, layer, category, Severity.INFO, { status_code: res.statusCode }, Date.now() - startTime, traceId);
      }
      return result;
    };

    return descriptor;
  };
}
