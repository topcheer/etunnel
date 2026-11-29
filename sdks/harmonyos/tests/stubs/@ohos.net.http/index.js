// Test stub for `@ohos.net.http` (NOT the platform API): enough of its shape
// for sdks/harmonyos/Etunnel.ets to run under Node. request() performs a real
// HTTP request through node:http so the edge-probe tests
// (tests/edge_probe.test.js) reach the Go fixture's fake edge; a destroyed
// client refuses further requests, like the platform's destroy(). Each call
// uses its own connection (keepAlive off): the SDK creates and destroys a
// client per request, so no warm pooled connection should outlive it.
const http = require('node:http');

const HttpDataType = { STRING: 0, OBJECT: 1, ARRAY_BUFFER: 2 };
const HttpMethod = {
  OPTIONS: 'OPTIONS', GET: 'GET', HEAD: 'HEAD', POST: 'POST', PUT: 'PUT',
  DELETE: 'DELETE', TRACE: 'TRACE', CONNECT: 'CONNECT'
};
const ResponseCode = { OK: 200 };

function createHttp() {
  let destroyed = false;
  return {
    request(url, options) {
      return new Promise((resolve, reject) => {
        if (destroyed) {
          reject(new Error('etunnel http stub: request() on a destroyed client'));
          return;
        }
        const o = options || {};
        const method = typeof o.method === 'string' && o.method.length > 0 ? o.method : 'GET';
        const headers = {};
        const src = o.header || {};
        for (const k of Object.keys(src)) {
          const v = src[k];
          headers[k] = Array.isArray(v) ? v.join(', ') : String(v);
        }
        let body = null;
        if (o.extraData !== undefined && o.extraData !== null) {
          if (o.extraData instanceof ArrayBuffer) body = Buffer.from(o.extraData);
          else if (typeof o.extraData === 'string') body = Buffer.from(o.extraData, 'utf8');
          else body = Buffer.from(JSON.stringify(o.extraData), 'utf8');
          if (body.length > 0 && headers['Content-Type'] === undefined && headers['content-type'] === undefined) {
            headers['Content-Type'] = 'application/octet-stream';
          }
        }
        const timeoutMs = (o.connectTimeout || 60000) + (o.readTimeout || 60000);
        const u = new URL(url);
        const req = http.request({
          protocol: u.protocol,
          hostname: u.hostname,
          port: u.port,
          path: u.pathname + u.search,
          method,
          headers,
          agent: new http.Agent({ keepAlive: false })
        }, (res) => {
          const chunks = [];
          res.on('data', (c) => chunks.push(c));
          res.on('end', () => {
            const buf = Buffer.concat(chunks);
            let result;
            if (o.expectDataType === HttpDataType.STRING) result = buf.toString('utf8');
            else if (o.expectDataType === HttpDataType.OBJECT) {
              try {
                result = JSON.parse(buf.toString('utf8'));
              } catch (e) {
                result = {};
              }
            } else {
              // copy out of the pooled chunk buffers into a standalone ArrayBuffer
              result = buf.buffer.slice(buf.byteOffset, buf.byteOffset + buf.byteLength);
            }
            const header = {};
            for (const k of Object.keys(res.headers)) header[k] = res.headers[k];
            const setCookie = res.headers['set-cookie'];
            resolve({
              responseCode: res.statusCode,
              header,
              result,
              cookies: setCookie ? setCookie.join('; ') : ''
            });
          });
          res.on('error', reject);
        });
        req.on('error', reject);
        req.setTimeout(timeoutMs, () => {
          req.destroy(new Error('etunnel http stub: request timed out after ' + timeoutMs + 'ms'));
        });
        if (body) req.write(body);
        req.end();
      });
    },
    on() {},
    off() {},
    destroy() {
      destroyed = true;
    }
  };
}

module.exports.http = { createHttp, HttpDataType, HttpMethod, ResponseCode };
