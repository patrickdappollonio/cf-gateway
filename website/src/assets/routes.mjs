export function traceRequest(host, requestPath) {
  if (host !== 'notes.example.com') {
    return { rule: 'No matching DNS record', target: 'No tunnel selected', stage: 'dns' };
  }

  const path = requestPath.split('?', 1)[0];
  if (path === '/notes' || path.startsWith('/notes/')) {
    return {
      rule: 'PathPrefix /notes',
      target: 'http://10.96.0.27:8080',
      stage: 'service',
    };
  }

  return { rule: 'Catch-all', target: 'http_status:404', stage: 'tunnel' };
}
