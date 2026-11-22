import { redirect } from '@sveltejs/kit';
import type { LayoutLoad } from './$types';

export const ssr = false;

export const load: LayoutLoad = async ({ fetch }) => {
  const token = localStorage.getItem('lintasan_token');

  if (!token) {
    throw redirect(302, '/login');
  }

  let forcePasswordChange = false;
  try {
    const res = await fetch('/api/auth/me', {
      headers: {
        Authorization: `Bearer ${token}`
      }
    });

    if (res.status === 403) {
      const body = await res.json().catch(() => ({}));
      if (body?.error === 'password_change_required') {
        forcePasswordChange = true;
      } else {
        throw new Error('forbidden');
      }
    } else if (!res.ok) {
      throw new Error('unauthorized');
    } else {
      const me = await res.json().catch(() => null);
      if (me?.must_change_password) {
        forcePasswordChange = true;
      }
    }
  } catch {
    localStorage.removeItem('lintasan_token');
    localStorage.removeItem('lintasan_user');
    throw redirect(302, '/login');
  }

  if (forcePasswordChange) {
    throw redirect(302, '/change-password');
  }

  return {};
};
