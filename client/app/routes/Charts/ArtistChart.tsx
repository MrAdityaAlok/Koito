import TopItemList from "~/components/TopItemList";
import Pagination from "~/components/Pagination";
import ChartLayout from "./ChartLayout";
import { useLoaderData, type LoaderFunctionArgs } from "react-router";
import { type Album, type PaginatedResponse, type Ranked } from "api/api";

export async function clientLoader({ request }: LoaderFunctionArgs) {
  const url = new URL(request.url);
  const page = url.searchParams.get("page") || "0";
  url.searchParams.set("page", page);

  const res = await fetch(
    `/apis/web/v1/top/artists?${url.searchParams.toString()}`,
  );
  if (!res.ok) {
    throw new Response("Failed to load top artists", { status: 500 });
  }

  const top_artists: PaginatedResponse<Album> = await res.json();
  return { top_artists };
}

export default function Artist() {
  const { top_artists: initialData } = useLoaderData<{
    top_artists: PaginatedResponse<Ranked<Album>>;
  }>();

  return (
    <ChartLayout
      title="Top Artists"
      initialData={initialData}
      endpoint="chart/top/artists"
      render={({ data, page, onNext, onPrev }) => (
        <div className="flex flex-col gap-5 text-sm md:text-[16px] w-11/12 max-w-[1000px]">
          <Pagination
            page={page}
            hasNextPage={data.has_next_page}
            onPrev={onPrev}
            onNext={onNext}
          />
          <TopItemList
            ranked
            separators
            data={data}
            className="w-full"
            type="artist"
            slug=""
          />
          <Pagination
            page={page}
            hasNextPage={data.has_next_page}
            onPrev={onPrev}
            onNext={onNext}
          />
        </div>
      )}
    />
  );
}
