import { useAppContext } from "~/providers/AppProvider";

export default function About() {
  const { currentVersion } = useAppContext();

  return (
    <div>
      <div className="w-full bg p-6 rounded-sm flex flex-col items-center gap-4">
        <div className="inline-flex items-center">
          <img
            src="/web-app-manifest-192x192.png"
            alt="koito logo"
            style={{ width: 70 }}
          />
          <h5 className="text-6xl font-semibold">Koito</h5>
        </div>
        <div className="px-2 py-1 rounded-sm bg-secondary">
          Koito {currentVersion}
        </div>
      </div>
    </div>
  );
}
