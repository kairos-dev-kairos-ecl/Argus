/**
 * An HTTP server that answers as Argus does, for tests that need no real one.
 */

import * as http from 'http';
import { AddressInfo } from 'net';

export interface Answer {
  status: number;
  body?: unknown;
  headers?: Record<string, string>;
  delay?: number;
  /** Ends the connection in the middle of the body */
  cut?: boolean;
}

export class FakeArgus {
  requests: { at: number; path: string; headers: http.IncomingHttpHeaders; signals: any[] }[] = [];
  url = '';
  private server: http.Server;

  /** Gives these answers in order, and 201 after that. */
  constructor(private answers: Answer[] = []) {
    this.server = http.createServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on('data', (chunk) => chunks.push(chunk));
      req.on('end', () => {
        const parsed = JSON.parse(Buffer.concat(chunks).toString());
        this.requests.push({
          at: Date.now(),
          path: req.url || '',
          headers: req.headers,
          signals: Array.isArray(parsed) ? parsed : [parsed],
        });
        const answer = this.answers.shift() || { status: 201 };
        setTimeout(() => {
          if (answer.cut) {
            res.writeHead(answer.status, { ...answer.headers, 'Content-Length': '1000' });
            res.write('{', () => res.destroy());
            return;
          }
          res.writeHead(answer.status, answer.headers);
          res.end(JSON.stringify(answer.body ?? {}));
        }, answer.delay ?? 0).unref();
      });
    });
  }

  get signals(): any[] {
    return this.requests.flatMap((request) => request.signals);
  }

  async start(port = 0): Promise<this> {
    await new Promise<void>((resolve) => this.server.listen(port, '127.0.0.1', resolve));
    this.url = `http://127.0.0.1:${(this.server.address() as AddressInfo).port}`;
    return this;
  }

  async stop(): Promise<void> {
    const closed = new Promise((resolve) => this.server.close(resolve));
    this.server.closeAllConnections();
    await closed;
  }
}
