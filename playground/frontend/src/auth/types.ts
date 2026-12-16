/** Stored credentials for the current session. */
export interface Credentials {
  token_type: string;
  sub: string;
  // Token fields are omitted in cookie mode (tokens live in HttpOnly cookies,
  // not in localStorage). They are only populated in the legacy Bearer flow.
  access_token?: string;
  id_token?: string;
  refresh_token?: string;
  expires_in?: number;
  expires_at?: string;
}

/** User identity information returned by the backend. */
export interface UserInfo {
  sub: string;
  name: string;
  email: string;
  picture: string;
  groups: string[];
}
