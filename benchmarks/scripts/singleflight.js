import http from 'k6/http';

// 100 VUs fire simultaneously for the SAME user key. Each request makes its own
// limiter call (C-04), so at most the user's remaining tokens get through. The file
// keeps its singleflight-era name so result files line up with past runs.
const BASE = __ENV.SIDECAR_URL || 'http://localhost:9090';
const USER = __ENV.SF_USER || 'singleflight-user';

export const options = {
  scenarios: {
    burst: {
      executor: 'shared-iterations',
      vus: 100,
      iterations: 100,
      maxDuration: '30s',
    },
  },
};

export default function () {
  http.get(`${BASE}/`, { headers: { 'X-User-ID': USER }, tags: { name: 'singleflight' } });
}
