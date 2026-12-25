import { apiClient } from './client';
import { parseAuthStatus, parseLogin, parseUser, type Credentials } from './contracts';

export const authApi = {
  async status(signal?: AbortSignal) {
    return parseAuthStatus(await apiClient.request('/api/auth/status', { auth: 'none', signal, timeoutMs: 12_000 }));
  },
  async initialize(credentials: Credentials) {
    await apiClient.request('/api/auth/initialize', { auth: 'none', method: 'POST', json: credentials, timeoutMs: 15_000 });
  },
  async login(credentials: Credentials) {
    return parseLogin(await apiClient.request('/Users/AuthenticateByName', {
      auth: 'none', method: 'POST', json: credentials, timeoutMs: 15_000,
    }));
  },
  async me() {
    return parseUser(await apiClient.request('/Users/Me', { auth: 'required', timeoutMs: 12_000 }));
  },
  logout() {
    return apiClient.request('/Sessions/Logout', { auth: 'required', method: 'POST', timeoutMs: 10_000 });
  },
};
