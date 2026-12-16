import { playgroundClient } from '@/api/client';
import type { Artifact } from '@/api/types';

/** An artifact's bytes, ready for the page: an object URL of a Blob in this document. */
export interface LoadedArtifact {
  url: string;
  name: string;
  mediaType: string;
}

/**
 * One read per artifact, shared by everything that shows it (`docs/principles.md`, 7.3): the
 * tile, the lightbox and a download all take the same promise. A read that failed is forgotten,
 * so "Try again" asks again.
 *
 * The bytes come through `GetArtifact` like any call (the session's cookie or bearer, the
 * owner check on the server), never from an address that could be opened without them. The
 * object URLs live as long as the document: a handful of images per conversation.
 */
const loaded = new Map<string, Promise<LoadedArtifact>>();

export function loadArtifact(artifact: Artifact): Promise<LoadedArtifact> {
  const known = loaded.get(artifact.artifactId);
  if (known) return known;
  const pending = playgroundClient
    // The tile says a failed read itself, with "Try again".
    .getArtifact({ artifactId: artifact.artifactId }, { handled: () => true })
    .then((response) => {
      const mediaType = response.artifact.mediaType || artifact.mediaType || 'application/octet-stream';
      return {
        url: URL.createObjectURL(new Blob([response.data], { type: mediaType })),
        name: response.artifact.name || artifact.name,
        mediaType,
      };
    });
  loaded.set(artifact.artifactId, pending);
  pending.catch(() => loaded.delete(artifact.artifactId));
  return pending;
}

/** Saves a loaded artifact under its name, the way a download link would. */
export function saveArtifact(file: LoadedArtifact): void {
  const link = document.createElement('a');
  link.href = file.url;
  link.download = file.name || 'download';
  link.rel = 'noopener';
  document.body.append(link);
  link.click();
  link.remove();
}
